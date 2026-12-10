package sites

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstall(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "plugins")
	module := filepath.Join(dir, "lumadl", "yt_dlp_plugins", "extractor", "lumadl_sites.py")
	stale := filepath.Join(filepath.Dir(module), "old_name.py")
	os.MkdirAll(filepath.Dir(module), 0o755)
	os.WriteFile(stale, []byte("x"), 0o644)
	os.WriteFile(module, []byte("old"), 0o644)

	got, err := Install(dir)
	if err != nil || got != dir {
		t.Fatalf("Install = %q, %v", got, err)
	}
	data, err := os.ReadFile(module)
	if err != nil || !strings.Contains(string(data), "class LumaDouyinShareIE(InfoExtractor)") {
		t.Fatalf("module %.80q, %v", data, err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale module left: %v", err)
	}
	if _, err := Install(dir); err != nil {
		t.Errorf("second install: %v", err)
	}
}

func TestSupported(t *testing.T) {
	for v, want := range map[string]bool{
		"2026.10.26": true, "2024.11.04": true, "2024.11.04.232804": true,
		"2024.10.22": false, "2023.12.30": false, "": false, "nightly": false,
	} {
		if Supported(v) != want {
			t.Errorf("Supported(%q) = %v", v, !want)
		}
	}
}
