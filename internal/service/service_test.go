package service

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestMigrateSystemdUnit(t *testing.T) {
	dir := t.TempDir()
	old := "[Unit]\nDescription=Firmary Bridge (connects your own Claude or ChatGPT plan to Firmary)\n" +
		"Documentation=https://github.com/Firmary/bridge\nAfter=network-online.target\nWants=network-online.target\n\n" +
		"[Service]\nType=simple\nExecStart=/usr/local/bin/firmary-link run --data-dir /srv/link\n" +
		"Restart=always\nRestartSec=5\nMemoryHigh=1536M\nMemoryMax=2G\nTasksMax=512\nNoNewPrivileges=yes\n" +
		"Environment=FOO=bar\n\n[Install]\nWantedBy=default.target\n"
	path := filepath.Join(dir, UnitName)
	if err := os.WriteFile(path, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}

	changed, err := migrateSystemdUnit(path)
	if err != nil || !changed {
		t.Fatalf("migrateSystemdUnit = %v, %v; want true, nil", changed, err)
	}
	gotBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := string(gotBytes)
	for _, banned := range []string{"MemoryHigh=", "MemoryMax=", "TasksMax="} {
		if strings.Contains(got, banned) {
			t.Errorf("migrated unit still contains %q:\n%s", banned, got)
		}
	}
	for _, keep := range []string{
		"ExecStart=/usr/local/bin/firmary-link run --data-dir /srv/link",
		"NoNewPrivileges=yes",
		"Environment=FOO=bar",
	} {
		if !strings.Contains(got, keep) {
			t.Errorf("migrated unit dropped %q:\n%s", keep, got)
		}
	}

	// Second run is a no-op.
	if changed, err := migrateSystemdUnit(path); err != nil || changed {
		t.Fatalf("second migrateSystemdUnit = %v, %v; want false, nil", changed, err)
	}

	// Custom limits or non-Bridge units are left untouched.
	custom := strings.Replace(old, "MemoryMax=2G", "MemoryMax=4G", 1)
	customPath := filepath.Join(dir, "custom.service")
	if err := os.WriteFile(customPath, []byte(custom), 0o644); err != nil {
		t.Fatal(err)
	}
	if changed, err := migrateSystemdUnit(customPath); err != nil || changed {
		t.Fatalf("custom unit changed: %v, %v", changed, err)
	}
	if b, _ := os.ReadFile(customPath); string(b) != custom {
		t.Error("custom unit contents modified")
	}

	other := strings.Replace(old, bridgeUnitDoc, "Documentation=https://example.com\n", 1)
	otherPath := filepath.Join(dir, "other.service")
	if err := os.WriteFile(otherPath, []byte(other), 0o644); err != nil {
		t.Fatal(err)
	}
	if changed, err := migrateSystemdUnit(otherPath); err != nil || changed {
		t.Fatalf("non-bridge unit changed: %v, %v", changed, err)
	}

	// Missing file and symlinks are ignored.
	if changed, err := migrateSystemdUnit(filepath.Join(dir, "missing.service")); err != nil || changed {
		t.Fatalf("missing unit: %v, %v", changed, err)
	}
	if runtime.GOOS != "windows" {
		target := filepath.Join(dir, "real.service")
		link := filepath.Join(dir, "link.service")
		if err := os.WriteFile(target, []byte(old), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if changed, err := migrateSystemdUnit(link); err != nil || changed {
			t.Fatalf("symlink unit changed: %v, %v", changed, err)
		}
	}
}
