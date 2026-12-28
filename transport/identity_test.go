package agenttls

import (
	"crypto/ed25519"
	"crypto/x509"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadOrCreate_generatesReloadsAndSecuresIdentity(t *testing.T) {
	// Given
	directory := t.TempDir()
	serverURL := "https://agent.example.test:10943"

	// When
	created, err := LoadOrCreate(directory, serverURL)
	if err != nil {
		t.Fatalf("generate identity: %v", err)
	}
	reloaded, err := LoadOrCreate(directory, serverURL)
	if err != nil {
		t.Fatalf("reload identity: %v", err)
	}

	// Then
	if created.Fingerprint != reloaded.Fingerprint {
		t.Fatal("reload generated a different identity")
	}
	certificate, err := x509.ParseCertificate(
		created.Certificate.Certificate[0],
	)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}
	if err := certificate.VerifyHostname("agent.example.test"); err != nil {
		t.Fatalf("hostname SAN: %v", err)
	}
	if certificate.NotAfter.Sub(
		certificate.NotBefore,
	) < 5*365*24*time.Hour-time.Hour {
		t.Fatalf(
			"certificate validity = %s, want approximately five years",
			certificate.NotAfter.Sub(certificate.NotBefore),
		)
	}
	if _, ok := created.Certificate.PrivateKey.(ed25519.PrivateKey); !ok {
		t.Fatalf(
			"private key type = %T, want ed25519.PrivateKey",
			created.Certificate.PrivateKey,
		)
	}
	assertFileMode(t, filepath.Join(directory, PrivateKeyFileName), 0o600)
	assertFileMode(t, filepath.Join(directory, CertificateFileName), 0o644)
}

func TestLoadOrCreate_rejectsInvalidURLAndMismatchedKey(t *testing.T) {
	// Given
	directory := t.TempDir()

	// When / Then
	if _, err := LoadOrCreate(
		directory,
		"http://agent.example.test",
	); err == nil {
		t.Fatal("HTTP URL accepted")
	}
	if _, err := LoadOrCreate(
		directory,
		"https://agent.example.test",
	); err != nil {
		t.Fatalf("generate identity: %v", err)
	}
	otherDirectory := t.TempDir()
	if _, err := LoadOrCreate(
		otherDirectory,
		"https://agent.example.test",
	); err != nil {
		t.Fatalf("generate other identity: %v", err)
	}
	otherKey, err := os.ReadFile(
		filepath.Join(otherDirectory, PrivateKeyFileName),
	)
	if err != nil {
		t.Fatalf("read other private key: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(directory, PrivateKeyFileName), otherKey, 0o600,
	); err != nil {
		t.Fatalf("replace private key: %v", err)
	}
	if _, err := LoadOrCreate(
		directory,
		"https://agent.example.test",
	); err == nil {
		t.Fatal("different private key accepted")
	}
}

func assertFileMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("mode %s = %04o, want %04o", path, got, want)
	}
}

func TestLoadOrCreate_ResumesOnlyMatchingStagedCertificate(t *testing.T) {
	const origin = "https://agent.example.test"
	dir := t.TempDir()
	original, err := LoadOrCreate(dir, origin)
	if err != nil {
		t.Fatal(err)
	}
	certPath := filepath.Join(dir, CertificateFileName)
	pending := pendingCertificate(certPath, original.Certificate.Leaf.PublicKey.(ed25519.PublicKey))
	if err := os.Rename(certPath, pending); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadExisting(dir); err == nil {
		t.Fatal("paired reload accepted unfinished identity")
	}
	if _, err := LoadOrCreate(dir, "https://other.example.test"); err == nil {
		t.Fatal("resumed creation with a different host")
	}
	if _, err := os.Stat(certPath); !os.IsNotExist(err) {
		t.Fatalf("certificate published before validation: %v", err)
	}
	recovered, err := LoadOrCreate(dir, origin)
	if err != nil || recovered.Fingerprint != original.Fingerprint {
		t.Fatalf("did not restore the original identity: %v", err)
	}
	if _, err := os.Stat(pending); !os.IsNotExist(err) {
		t.Fatalf("staged certificate still present: %v", err)
	}
	assertFileMode(t, certPath, 0o644)
	assertFileMode(t, filepath.Join(dir, PrivateKeyFileName), 0o600)
	if err := os.Remove(certPath); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreate(dir, origin); err == nil {
		t.Fatal("replaced missing certificate without staged evidence")
	}
}

func TestLoadOrCreate_DoesNotReplaceCertificateWithoutKey(t *testing.T) {
	dir := t.TempDir()
	const origin = "https://agent.example.test"
	if _, err := LoadOrCreate(dir, origin); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(dir, PrivateKeyFileName)
	if err := os.Remove(key); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreate(dir, origin); err == nil {
		t.Fatal("replaced incomplete identity")
	}
	if _, err := os.Stat(key); !os.IsNotExist(err) {
		t.Fatalf("unexpected key created: %v", err)
	}
}

func TestLoadOrCreate_CleansUpFailedCertificateStaging(t *testing.T) {
	dir := t.TempDir()
	// Allow new files but deny opening the directory for sync.
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	if probe, err := os.Open(dir); err == nil {
		_ = probe.Close()
		t.Skip("directory permissions are not enforced")
	}
	for range 3 {
		if _, err := LoadOrCreate(dir, "https://localhost"); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("expected directory sync failure, got %v", err)
		}
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("failed staging left files: %v, %v", entries, err)
	}
}

func TestIdentityReloadConfirmsInterruptedCertificatePublication(t *testing.T) {
	const origin = "https://agent.example.test"
	for _, existing := range []bool{true, false} {
		dir := t.TempDir()
		want, err := LoadOrCreate(dir, origin)
		if err != nil {
			t.Fatal(err)
		}
		cert := filepath.Join(dir, CertificateFileName)
		pending := pendingCertificate(cert, want.Certificate.Leaf.PublicKey.(ed25519.PublicKey))
		// Both names are visible if the sync following the final link failed.
		if err := os.Link(cert, pending); err != nil {
			t.Fatal(err)
		}
		reload := func() (Identity, error) {
			if existing {
				return LoadExisting(dir)
			}
			return LoadOrCreate(dir, origin)
		}
		// Permit reading the files but deny opening their directory for sync.
		if err := os.Chmod(dir, 0o300); err != nil {
			t.Fatal(err)
		}
		probe, openErr := os.Open(dir)
		if openErr == nil {
			_ = probe.Close() // Privileged test users can bypass the permission check.
		}
		_, reloadErr := reload()
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if os.IsPermission(openErr) && !errors.Is(reloadErr, os.ErrPermission) {
			t.Errorf("existing=%t: returned unconfirmed identity: %v", existing, reloadErr)
		}
		got, err := reload()
		if err != nil || got.Fingerprint != want.Fingerprint {
			t.Fatalf("existing=%t: identity after retry: %v", existing, err)
		}
		if _, err := os.Stat(pending); !os.IsNotExist(err) {
			t.Fatalf("existing=%t: staged certificate not retired: %v", existing, err)
		}
	}
}
