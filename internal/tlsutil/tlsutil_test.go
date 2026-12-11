package tlsutil

import (
	"os"
	"testing"
	"time"
)

func TestCertReloaderPicksUpRotatedCert(t *testing.T) {
	dir := t.TempDir()

	certFile, keyFile, err := EnsureServerCert(dir)
	if err != nil {
		t.Fatal(err)
	}
	reloader, err := NewCertReloader(certFile, keyFile, nil)
	if err != nil {
		t.Fatal(err)
	}
	first, err := reloader.GetCertificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	if first == nil || len(first.Certificate) == 0 {
		t.Fatal("expected a loaded certificate")
	}

	if err := os.Remove(certFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(keyFile); err != nil {
		t.Fatal(err)
	}
	rotatedCert, rotatedKey, err := EnsureServerCert(dir)
	if err != nil {
		t.Fatal(err)
	}
	if rotatedCert != certFile || rotatedKey != keyFile {
		t.Fatalf("unexpected rotated paths: %s %s", rotatedCert, rotatedKey)
	}
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(certFile, future, future); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(keyFile, future, future); err != nil {
		t.Fatal(err)
	}

	second, err := reloader.GetCertificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	if second == first {
		t.Fatal("expected the reloader to pick up the rotated certificate")
	}
}

func TestCertReloaderKeepsPreviousCertOnBrokenFiles(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile, err := EnsureServerCert(dir)
	if err != nil {
		t.Fatal(err)
	}
	reloader, err := NewCertReloader(certFile, keyFile, nil)
	if err != nil {
		t.Fatal(err)
	}
	first, err := reloader.GetCertificate(nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(certFile, []byte("not a cert"), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(certFile, future, future); err != nil {
		t.Fatal(err)
	}

	got, err := reloader.GetCertificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	if got != first {
		t.Fatal("broken files must not replace the working certificate")
	}
}
