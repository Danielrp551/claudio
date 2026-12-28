package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every command reads the configuration, join included, so a damaged one has
// to come with the way out. Quietly starting from defaults would drop the trust
// limits the person set.
func TestADamagedConfigurationSaysWhatToDo(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDIO_CONFIG_DIR", dir)
	path := filepath.Join(dir, FileConfig)
	zeros := make([]byte, 321)
	if err := os.WriteFile(path, zeros, 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := Load()
	if err == nil {
		t.Fatal("a zeroed configuration loaded")
	}
	for _, want := range []string{path, "every one of them is zero", "join again", "claudio trust", "claudio expose"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not say %q: %v", want, err)
		}
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, zeros) {
		t.Error("loading a damaged configuration changed the file")
	}
}

func TestSaveAndLoadAgree(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "new", ".claudio")
	t.Setenv("CLAUDIO_CONFIG_DIR", dir)

	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	c.Workspace = "casa"
	c.Expose = []string{"tools"}
	if err := c.Save(); err != nil {
		t.Fatal(err)
	}
	got, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if got.Workspace != "casa" || len(got.Expose) != 1 || got.Expose[0] != "tools" {
		t.Fatalf("loaded %+v, want what was saved", got)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp") {
			t.Errorf("a temporary file was left: %s", e.Name())
		}
	}
}
