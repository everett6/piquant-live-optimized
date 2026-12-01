package experiment

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStandardDatasetsNeverReplaceExistingFiles(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "btcusdt_sample.jsonl")
	if err := os.WriteFile(p, []byte("real data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := GenerateStandardDatasets(dir); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != "real data" {
		t.Fatal("existing dataset was overwritten")
	}
	if _, err := os.Stat(filepath.Join(dir, "ethusdt_sample.jsonl")); err != nil {
		t.Fatalf("missing dataset not created: %v", err)
	}
}
