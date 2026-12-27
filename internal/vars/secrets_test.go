package vars

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, root, rel, body string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	return p
}

const sopsYAML = `db_password: ENC[AES256_GCM,data:Zm9v,iv:aXY=,tag:dGFn,type:str]
api_token: ENC[AES256_GCM,data:YmFy,iv:aXY=,tag:dGFn,type:str]
sops:
    age:
        - recipient: age1xyz
    lastmodified: "2026-10-07T00:00:00Z"
    mac: ENC[AES256_GCM,data:bWFj,iv:aXY=,tag:dGFn,type:str]
    version: 3.9.0
`

// a fake sops: --decrypt prints a known plaintext; --extract one key.
const fakeSops = `#!/bin/sh
case "$*" in
  *--extract*db_password*) printf 'sops-db-pw\n' ;;
  *--decrypt*) printf 'db_password: sops-db-pw\napi_token: t\n' ;;
  *) exit 1 ;;
esac
`

func TestSecretsDiscoveryAndSopsReveal(t *testing.T) {
	root := t.TempDir()
	bin := t.TempDir()
	writeFile(t, bin, "sops", fakeSops, 0o755)
	writeFile(t, root, "secrets/prod.enc.yaml", sopsYAML, 0o644)
	writeFile(t, root, "ansible/group_vars/all/vault.yml", "$ANSIBLE_VAULT;1.1;AES256\n6161\n", 0o644)
	writeFile(t, root, "ansible/group_vars/all/main.yml", "app_port: 80\napi_key: !vault |\n  $ANSIBLE_VAULT;1.1;AES256\n  6161\n", 0o644)
	writeFile(t, root, ".terraform/x.yml", "a: !vault |\n  x\n", 0o644)

	s := NewSecrets(root, []VaultProject{{Dir: filepath.Join(root, "ansible")}})
	s.Environ = func() []string { return []string{"AWS_PROFILE=dev", "HOME=/x", "PATH=" + bin + ":/usr/bin:/bin"} }
	s.LookPath = func(n string) (string, error) {
		if n == "sops" {
			return filepath.Join(bin, "sops"), nil
		}
		return "", exec.ErrNotFound
	}
	list := s.List(context.Background(), true)
	byName := map[string]Secret{}
	for _, x := range list {
		byName[x.Kind+":"+x.Name] = x
	}
	if len(list) != 5 {
		t.Fatalf("got %d secrets: %+v", len(list), list)
	}
	if x := byName["sops:db_password"]; x.State != "can-decrypt" || !x.Revealable || x.Line != 1 || x.File != "secrets/prod.enc.yaml" {
		t.Errorf("sops %+v", x)
	}
	if x := byName["vault-inline:api_key"]; x.State != "tool-missing" || x.Revealable || x.Line != 2 {
		t.Errorf("inline %+v", x)
	}
	if x := byName["vault-file:vault.yml"]; x.State != "tool-missing" {
		t.Errorf("vault file %+v", x)
	}
	if x := byName["env:AWS_PROFILE"]; x.State != "names-only" || x.Revealable || strings.Contains(x.Message, "dev") {
		t.Errorf("env %+v", x)
	}
	_, v, err := s.Reveal(context.Background(), byName["sops:db_password"].ID)
	if err != nil || v != "sops-db-pw" {
		t.Fatalf("reveal %q %v", v, err)
	}
	if _, _, err := s.Reveal(context.Background(), byName["env:AWS_PROFILE"].ID); err == nil {
		t.Fatal("env vars must not be revealable")
	}
	if _, _, err := s.Reveal(context.Background(), "sops\x1f../../etc/passwd\x1fx"); err == nil {
		t.Fatal("unknown ids must be refused")
	}
}

func TestStderrError(t *testing.T) {
	const python = "/lib/python3.15/site-packages/ansible/_internal/_ssh/_ssh_agent.py:17: CryptographyDeprecationWarning: DSA is deprecated.\n" +
		"  from cryptography.hazmat.primitives.asymmetric.dsa import (\n"
	const failed = "Decryption failed (no vault secrets were found that could decrypt)."
	for name, c := range map[string]struct{ stderr, want string }{
		"python warning, new prefix":    {python + "[ERROR]: " + failed + "\n\n<<< caused by >>>\n\nmore\n", failed},
		"python warning, old prefix":    {python + "ERROR! " + failed + "\n", failed},
		"no warning, new prefix":        {"[ERROR]: " + failed + "\n", failed},
		"no warning, old prefix":        {"ERROR! " + failed + "\nmore\n", failed},
		"ansible warnings, then error":  {"[WARNING]: odd\n[DEPRECATION WARNING]: old\n[ERROR]: " + failed + "\n", failed},
		"wrapped warning, then error":   {"[WARNING]: a long warning that\nwent on\nERROR! " + failed + "\n", failed},
		"warnings, then unprefixed":     {python + "[WARNING]: odd\nusage: ansible-vault\nmore\n", "usage: ansible-vault"},
		"python warning without source": {"sys:1: ResourceWarning: unclosed file\nboom\n", "boom"},
		"only python warnings":          {python + python, ""},
		"only warnings":                 {python + "[WARNING]: odd\n[WARNING]: odder\n", "[WARNING]: odd"},
		"empty":                         {"", ""},
		"blank":                         {"\n \n", ""},
		"sops":                          {"Failed to get the data key required to decrypt the SOPS file.\n\nGroup 0: FAILED\n  age1xyz: FAILED\n", "Failed to get the data key required to decrypt the SOPS file."},
		"indented first line":           {"\n  boom\nmore\n", "boom"},
	} {
		if got := stderrError(c.stderr); got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}

// Real ansible-vault round trip: encrypt_string → inline value → reveal.
func TestVaultRoundTrip(t *testing.T) {
	if _, err := exec.LookPath("ansible-vault"); err != nil {
		t.Skip("ansible-vault not installed")
	}
	root := t.TempDir()
	proj := filepath.Join(root, "ansible")
	pw := writeFile(t, root, "ansible/.vault_pass", "correct-horse\n", 0o600)
	vars := writeFile(t, root, "ansible/group_vars/all.yml", "app_port: 80\ndb_password: Plain-Text-Pw1\n", 0o644)
	s := NewSecrets(root, []VaultProject{{Dir: proj, PasswordFile: pw}})
	ctx := context.Background()

	src, _ := os.ReadFile(vars)
	key, val, err := PlainAssignment(src, 2)
	if err != nil || key != "db_password" || val != "Plain-Text-Pw1" {
		t.Fatalf("%s %s %v", key, val, err)
	}
	block, err := s.EncryptString(ctx, vars, key, val)
	if err != nil || !strings.HasPrefix(block, "db_password: !vault |") || strings.Contains(block, "Plain-Text") {
		t.Fatalf("%v\n%s", err, block)
	}
	if err := os.WriteFile(vars, ReplaceLine(src, 2, block), 0o644); err != nil {
		t.Fatal(err)
	}
	var sec Secret
	for _, x := range s.List(ctx, true) {
		if x.Name == "db_password" {
			sec = x
		}
	}
	if sec.State != "can-decrypt" {
		t.Fatalf("%+v", sec)
	}
	if _, v, err := s.Reveal(ctx, sec.ID); err != nil || v != "Plain-Text-Pw1" {
		t.Fatalf("reveal %q %v", v, err)
	}
	if err := os.WriteFile(pw, []byte("wrong\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s2 := NewSecrets(root, s.Projects)
	for _, x := range s2.List(ctx, true) {
		if x.Name == "db_password" && x.State != "wrong-password" {
			t.Fatalf("wrong password: %+v", x)
		}
	}
	// no password configured at all: locked until the password is typed
	s3 := NewSecrets(root, []VaultProject{{Dir: proj}})
	s3.Environ = func() []string { return []string{"PATH=" + os.Getenv("PATH")} }
	if ids := s3.VaultIDs(vars); len(ids) != 1 || ids[0].Label != "default" || !ids[0].Prompt || ids[0].Unlocked {
		t.Fatalf("ids %+v", ids)
	}
	if x := secretNamed(t, s3, "db_password"); x.State != "locked" || x.Revealable {
		t.Fatalf("no password: %+v", x)
	}
	if _, err := s3.EncryptString(ctx, vars, "k", "v"); !errors.Is(err, ErrLocked) {
		t.Fatalf("encrypt while locked: %v", err)
	}
	if _, err := s3.Unlock(ctx, proj, "", "not-it"); !errors.Is(err, ErrWrongPassword) {
		t.Fatalf("wrong typed password: %v", err)
	}
	if checked, err := s3.Unlock(ctx, proj, "default", "correct-horse"); err != nil || !checked {
		t.Fatalf("unlock: %v %v", checked, err)
	}
	if ids := s3.VaultIDs(vars); !ids[0].Unlocked {
		t.Fatalf("ids %+v", ids)
	}
	if x := secretNamed(t, s3, "db_password"); x.State != "can-decrypt" {
		t.Fatalf("unlocked: %+v", x)
	}
	if v := revealed(t, s3, "db_password"); v != "Plain-Text-Pw1" {
		t.Fatalf("reveal %q", v)
	}
	if f := s3.TypedVault(proj, 4); len(f.Args) != 1 || f.Args[0] != "--vault-password-file=/dev/fd/4" || len(f.Passwords) != 1 || f.Passwords[0] != "correct-horse" {
		t.Fatalf("flags %+v", f)
	}
	s3.Lock(proj, "default")
	if x := secretNamed(t, s3, "db_password"); x.State != "locked" {
		t.Fatalf("locked again: %+v", x)
	}
}

// A `label@prompt` identity in ansible.cfg is typed in the console: ansible
// gets the identity list with that entry pointing at a pipe, or without it
// while locked, and never prompts.
func TestPromptIdentityIsTyped(t *testing.T) {
	root := t.TempDir()
	proj := filepath.Join(root, "ansible")
	cfg := writeFile(t, root, "ansible/ansible.cfg", "[defaults]\nvault_identity_list = dev@.dev_pass, prod@prompt\n", 0o644)
	s := NewSecrets(root, []VaultProject{{Dir: proj, Config: cfg}})
	s.Environ = func() []string { return nil }
	ids := s.VaultIDs(filepath.Join(proj, "x"))
	if len(ids) != 2 || ids[0].Prompt || !ids[1].Prompt || ids[1].Label != "prod" {
		t.Fatalf("ids %+v", ids)
	}
	dev := "dev@" + filepath.Join(proj, ".dev_pass")
	if f := s.TypedVault(proj, 3); len(f.Env) != 1 || f.Env[0] != "ANSIBLE_VAULT_IDENTITY_LIST="+dev || len(f.Passwords) != 0 {
		t.Fatalf("locked: %+v", f)
	}
	s.Keyring.Set(proj, "prod", "pw")
	if f := s.TypedVault(proj, 3); f.Env[0] != "ANSIBLE_VAULT_IDENTITY_LIST="+dev+",prod@/dev/fd/3" || len(f.Passwords) != 1 || len(f.Args) != 0 {
		t.Fatalf("unlocked: %+v", f)
	}
	vp := s.project(filepath.Join(proj, "x"))
	s.Keyring.Forget(proj, "prod")
	if !s.locked(vp, "prod") || s.locked(vp, "dev") || s.locked(vp, "") {
		t.Fatal("prod is locked; dev and unlabelled values open with dev's password file")
	}
}

func TestPlainAssignment(t *testing.T) {
	src := []byte("a: 1\n  nested: x\nb: \"{{ v }}\"\nc: |\n  multi\nd: 'quoted pw'\n")
	for line, ok := range map[int]bool{1: true, 2: false, 3: false, 4: false, 6: true, 99: false} {
		_, _, err := PlainAssignment(src, line)
		if (err == nil) != ok {
			t.Errorf("line %d: %v", line, err)
		}
	}
	if _, v, _ := PlainAssignment(src, 6); v != "quoted pw" {
		t.Errorf("got %q", v)
	}
}
