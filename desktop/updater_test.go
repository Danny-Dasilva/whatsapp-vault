package main

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func TestIsNewerSemver(t *testing.T) {
	cases := []struct {
		latest  string
		current string
		want    bool
	}{
		{"v1.1.0", "v1.0.7", true},
		{"v1.0.8", "v1.0.7", true},
		{"v2.0.0", "v1.9.9", true},
		{"v1.0.7", "v1.0.7", false},
		{"v1.0.6", "v1.0.7", false},
		{"v1.1.0", "v1.1.0-dev", true},
	}
	for _, tc := range cases {
		if got := isNewerSemver(tc.latest, tc.current); got != tc.want {
			t.Errorf("isNewerSemver(%q, %q) = %v, want %v", tc.latest, tc.current, got, tc.want)
		}
	}
}

func TestVerifyChecksumAndUnzip(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "whatsapp-vault-windows.zip")

	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create("whatsapp-vault/README.md")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("hello vault"))
	_ = zw.Close()
	_ = f.Close()

	raw, _ := os.ReadFile(zipPath)
	sum := sha256.Sum256(raw)
	sumsPath := filepath.Join(dir, "SHA256SUMS.txt")
	_ = os.WriteFile(sumsPath, []byte(hex.EncodeToString(sum[:])+"  whatsapp-vault-windows.zip\n"), 0o644)

	if err := verifyChecksum(zipPath, sumsPath, "whatsapp-vault-windows.zip"); err != nil {
		t.Fatalf("expected valid checksum, got %v", err)
	}

	outDir := filepath.Join(dir, "out")
	if err := unzipDir(zipPath, outDir); err != nil {
		t.Fatalf("unzip failed: %v", err)
	}
	root := unwrapSingleDir(outDir)
	got, err := os.ReadFile(filepath.Join(root, "README.md"))
	if err != nil || string(got) != "hello vault" {
		t.Fatalf("unexpected extracted content: %q (%v)", string(got), err)
	}
}
