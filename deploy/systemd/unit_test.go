// Package systemd holds the systemd user unit for sailord.
package systemd

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestUnitVerifies runs systemd-analyze verify on the unit, with ExecStart
// pointed at an executable that exists (verify checks it) and failing on
// any warning, so typos in keys or values are caught.
func TestUnitVerifies(t *testing.T) {
	tool, err := exec.LookPath("systemd-analyze")
	if err != nil {
		t.Skip("systemd-analyze not installed")
	}
	unit, err := os.ReadFile("sailord.service")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(unit), "ExecStart=%h/go/bin/sailord\n") {
		t.Fatalf("ExecStart changed; update this test:\n%s", unit)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	patched := strings.Replace(string(unit), "%h/go/bin/sailord", self, 1)
	path := filepath.Join(t.TempDir(), "sailord.service")
	if err := os.WriteFile(path, []byte(patched), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(tool, "--user", "verify", path).CombinedOutput()
	if err != nil || len(strings.TrimSpace(string(out))) > 0 {
		t.Errorf("systemd-analyze verify: %v\n%s", err, out)
	}
}
