package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Exercise the published shell entry point with a local release. The fake
// system tools never contact the user's service manager or ask for sudo.
func TestReleaseInstaller(t *testing.T) {
	for _, scenario := range []string{"fresh", "upgrade", "unverified", "denied", "legacy", "custom"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			cmd := exec.Command("sh", "testdata/installer.sh", scenario)
			cmd.Env = append(os.Environ(), "HOME="+dir, "PATH="+dir+":"+os.Getenv("PATH"),
				"LANEWAY_INSTALL_DIR="+filepath.Join(dir, "bin"), "LANEWAY_BASE_URL=file://"+dir)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
		})
	}
}
