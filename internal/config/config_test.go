package config

import "testing"

func TestFileLimits(t *testing.T) {
	env := map[string]string{"DATABASE_URL": "postgres://x", "AUTH_ISSUER": "http://auth", "AUTH_CLIENT_SECRET": "s"}
	getenv := func(k string) string { return env[k] }
	cfg, err := Load(getenv)
	if err != nil || cfg.FileBytes != 0 || cfg.AccountFileBytes != 0 || cfg.TenantFileBytes != 0 {
		t.Fatalf("defaults = %+v, %v", cfg, err)
	}
	env["COLLAB_FILE_BYTES"], env["COLLAB_ACCOUNT_FILE_BYTES"], env["COLLAB_TENANT_FILE_BYTES"] = "1048576", "10485760", "104857600"
	if cfg, err = Load(getenv); err != nil || cfg.FileBytes != 1<<20 || cfg.AccountFileBytes != 10<<20 || cfg.TenantFileBytes != 100<<20 {
		t.Fatalf("set = %+v, %v", cfg, err)
	}
	for _, bad := range []string{"0", "-1", "5MB"} {
		env["COLLAB_FILE_BYTES"] = bad
		if _, err := Load(getenv); err == nil {
			t.Errorf("%q was taken", bad)
		}
	}
}

// AUDIT_READERS is a comma-separated list, and the old key stops the start.
func TestAuditReaders(t *testing.T) {
	env := map[string]string{"DATABASE_URL": "postgres://x", "AUTH_ISSUER": "http://auth", "AUTH_CLIENT_SECRET": "s", "AUDIT_READERS": " t10-ops, t10-console "}
	getenv := func(k string) string { return env[k] }
	cfg, err := Load(getenv)
	if err != nil || len(cfg.AuditReaders) != 2 || cfg.AuditReaders[0] != "t10-ops" || cfg.AuditReaders[1] != "t10-console" {
		t.Fatalf("readers = %v, %v", cfg.AuditReaders, err)
	}
	env["AUDIT_OPS_KEY"] = "k"
	if _, err := Load(getenv); err == nil || err.Error() != "AUDIT_OPS_KEY was removed: set AUDIT_READERS, naming t10-ops' service account, instead" {
		t.Fatalf("the old key: %v", err)
	}
}

// CODE_HOOK_KEY is optional: without it, collab starts and the hook routes
// answer 503.
func TestCodeHookKey(t *testing.T) {
	env := map[string]string{"DATABASE_URL": "postgres://x", "AUTH_ISSUER": "http://auth", "AUTH_CLIENT_SECRET": "s"}
	getenv := func(k string) string { return env[k] }
	if cfg, err := Load(getenv); err != nil || cfg.CodeHookKey != "" {
		t.Fatalf("unset = %q, %v", cfg.CodeHookKey, err)
	}
	env["CODE_HOOK_KEY"] = " abc123 "
	if cfg, err := Load(getenv); err != nil || cfg.CodeHookKey != "abc123" {
		t.Fatalf("set = %q, %v", cfg.CodeHookKey, err)
	}
}
