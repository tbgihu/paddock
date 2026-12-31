package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func shaOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Every download that runs on the Mac itself names one version and one SHA-256.
func TestPins(t *testing.T) {
	version := regexp.MustCompile(`/(v?\d+\.\d+\.\d+|[0-9a-f]{40})/[^/]+$`)
	for _, p := range []tool{tartTool, softnetTool, gvproxyTool, brewInstaller} {
		if !strings.HasPrefix(p.url, "https://") || !version.MatchString(p.url) {
			t.Errorf("%s names no fixed version", p.url)
		}
		if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(p.sha256) {
			t.Errorf("%s: %q is not a SHA-256", p.url, p.sha256)
		}
	}
}

func TestInstallTool(t *testing.T) {
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "thing", Mode: 0o755, Size: 2})
	_, _ = tw.Write([]byte("v1"))
	_ = tw.Close()
	_ = gz.Close()
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		_, _ = w.Write(archive.Bytes())
	}))
	defer srv.Close()

	good := tool{srv.URL + "/1.0.0/thing.tar.gz", shaOf(archive.Bytes())}
	stamp := func(dir string) string { b, _ := os.ReadFile(filepath.Join(dir, ".thing.version")); return string(b) }
	install := func(dir string, p tool) (puts int, err error) {
		err = installTool(context.Background(), dir, p, func(from string) error {
			puts++
			if b, _ := os.ReadFile(filepath.Join(from, "thing")); string(b) != "v1" {
				return fmt.Errorf("unpacked %q", b)
			}
			return nil
		})
		return puts, err
	}

	// A publisher's file that changed under the same name is refused, and nothing is put in place.
	dir := t.TempDir()
	if puts, err := install(dir, tool{good.url, shaOf([]byte("what was pinned"))}); err == nil || puts != 0 || stamp(dir) != "" {
		t.Fatalf("a changed file: %d installed, stamp %q, error %v", puts, stamp(dir), err)
	}

	// Whatever is in place (nothing; the same version, or a newer one, from a Paddock that
	// installed the newest release; another file at the same address) gives way to the pinned
	// one, once: run again, nothing is fetched.
	for _, before := range []string{"", "1.0.0", "9.0.0", good.url + " " + shaOf([]byte("another"))} {
		dir := t.TempDir()
		if before != "" {
			_ = os.WriteFile(filepath.Join(dir, ".thing.version"), []byte(before), 0o644)
		}
		if puts, err := install(dir, good); err != nil || puts != 1 {
			t.Fatalf("over %q: %d installed, %v", before, puts, err)
		}
		requests = 0
		if puts, err := install(dir, good); err != nil || puts != 0 || requests != 0 {
			t.Errorf("over %q, again: %d installed, %d requests, %v", before, puts, requests, err)
		}
	}
}

func TestSignedBy(t *testing.T) {
	// Apple's own program has a whole signature, but no Developer ID.
	if err := signedBy("/bin/ls", tartTeam); err == nil {
		t.Error("a program of another signer passed")
	}
	unsigned := filepath.Join(t.TempDir(), "unsigned")
	_ = os.WriteFile(unsigned, []byte("#!/bin/sh\n"), 0o755)
	if err := signedBy(unsigned, tartTeam); err == nil {
		t.Error("an unsigned program passed")
	}
	if app := prefix + "/tart.app"; fileExists(app) { // where Paddock is installed
		if err := signedBy(app, tartTeam); err != nil {
			t.Error(err)
		}
		if err := signedBy(app, "AAAAAAAAAA"); err == nil {
			t.Error("Tart passed as another team's")
		}
	}
}

func TestHomebrewInstaller(t *testing.T) {
	ran := filepath.Join(t.TempDir(), "ran")
	script := []byte(`[ "$NONINTERACTIVE" = 1 ] && touch "` + ran + `"`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(script) }))
	defer srv.Close()
	pinned := brewInstaller
	defer func() { brewInstaller = pinned }()
	log, err := os.Create(filepath.Join(t.TempDir(), "setup.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	s := &setup{ctx: context.Background(), log: log}

	brewInstaller = tool{srv.URL + "/install.sh", shaOf([]byte("what was pinned"))}
	if err := s.homebrew(); err == nil || fileExists(ran) {
		t.Fatalf("a changed script ran: %v", err)
	}
	brewInstaller.sha256 = shaOf(script)
	if err := s.homebrew(); err != nil || !fileExists(ran) {
		t.Fatalf("the pinned script didn't run: %v", err)
	}
}
