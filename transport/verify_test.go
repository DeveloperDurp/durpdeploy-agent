package agenttls

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"strings"
	"testing"
	"time"
)

func TestNewClientConfig_acceptsOnlyPinnedValidSelfSignedHostname(
	t *testing.T,
) {
	// Given
	identity, err := LoadOrCreate(t.TempDir(), "https://localhost")
	if err != nil {
		t.Fatalf("create server identity: %v", err)
	}
	// When
	config, err := NewClientConfig(
		"https://localhost",
		[]Fingerprint{identity.Fingerprint},
	)
	if err != nil {
		t.Fatalf("new client config: %v", err)
	}
	checkClient(t, identity.Certificate, config, "")
}

func TestNewBootstrapClientConfig_acceptsMismatchedSANForBootstrap(
	t *testing.T,
) {
	// Given
	identity := selfSignedCertificate(t, certificateTestOptions{
		hostnames: []string{"bootstrap-peer.example.test"},
		notBefore: time.Now().Add(-time.Minute),
		notAfter:  time.Now().Add(time.Hour),
	})

	// When
	config, err := NewBootstrapClientConfig("https://localhost")
	if err != nil {
		t.Fatalf("new bootstrap client config: %v", err)
	}
	if config.MinVersion != tls.VersionTLS13 {
		t.Fatalf(
			"bootstrap client min version = %v, want TLS 1.3",
			config.MinVersion,
		)
	}
	checkClient(t, identity, config, "")
}

func TestNewPairingBootstrapClientConfig_enforcesPinnedBootstrapPeer(
	t *testing.T,
) {
	// Given
	identity := selfSignedCertificate(t, certificateTestOptions{
		hostnames: []string{"pairing-peer.example.test"},
		notBefore: time.Now().Add(-time.Minute),
		notAfter:  time.Now().Add(time.Hour),
	})
	t.Run("accepts matching fingerprint", func(t *testing.T) {
		// When
		config, err := NewPairingBootstrapClientConfig(
			"https://localhost",
			FingerprintOf(identity.Certificate[0]),
		)
		if err != nil {
			t.Fatalf("new pairing bootstrap client config: %v", err)
		}
		if config.MinVersion != tls.VersionTLS13 {
			t.Fatalf("client min version = %v, want TLS 1.3", config.MinVersion)
		}
		checkClient(t, identity, config, "")
	})

	t.Run("rejects wrong fingerprint", func(t *testing.T) {
		// When
		config, err := NewPairingBootstrapClientConfig(
			"https://localhost",
			Fingerprint{},
		)
		if err != nil {
			t.Fatalf("new pairing bootstrap client config: %v", err)
		}
		checkClient(t, identity, config, "fingerprint is not pinned")
	})
}

func TestNewClientConfig_rejectsWrongPinHostnameAndExpiry(t *testing.T) {
	// Given
	valid, err := LoadOrCreate(t.TempDir(), "https://localhost")
	if err != nil {
		t.Fatalf("create server identity: %v", err)
	}
	wrongHost, err := LoadOrCreate(t.TempDir(), "https://other.example.test")
	if err != nil {
		t.Fatalf("create wrong-host identity: %v", err)
	}
	expired := selfSignedCertificate(t, certificateTestOptions{
		hostnames: []string{"localhost"},
		notBefore: time.Now().Add(-2 * time.Hour),
		notAfter:  time.Now().Add(-time.Hour),
	})
	notSelfSigned := certificateSignedByOtherKey(t, "localhost")

	cases := []struct {
		name        string
		certificate tls.Certificate
		pins        []Fingerprint
		want        string
	}{
		{"wrong pin", valid.Certificate, []Fingerprint{{}}, "fingerprint is not pinned"},
		{
			"wrong hostname",
			wrongHost.Certificate,
			[]Fingerprint{wrongHost.Fingerprint}, "not localhost",
		},
		{
			"expired",
			expired,
			[]Fingerprint{FingerprintOf(expired.Certificate[0])}, "outside its validity window",
		},
		{
			"not self-signed",
			notSelfSigned,
			[]Fingerprint{FingerprintOf(notSelfSigned.Certificate[0])}, "not self-signed",
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			// When
			config, err := NewClientConfig("https://localhost", test.pins)
			if err != nil {
				t.Fatalf("new client config: %v", err)
			}
			checkClient(t, test.certificate, config, test.want)
		})
	}
}

func TestNewClientConfig_acceptsOldAndNewPinsDuringRotation(t *testing.T) {
	// Given
	oldIdentity, err := LoadOrCreate(t.TempDir(), "https://localhost")
	if err != nil {
		t.Fatalf("create old identity: %v", err)
	}
	newIdentity, err := LoadOrCreate(t.TempDir(), "https://localhost")
	if err != nil {
		t.Fatalf("create new identity: %v", err)
	}
	pins := []Fingerprint{oldIdentity.Fingerprint, newIdentity.Fingerprint}
	config, err := NewClientConfig("https://localhost", pins)
	if err != nil {
		t.Fatal(err)
	}
	checkClient(t, oldIdentity.Certificate, config, "")
	checkClient(t, newIdentity.Certificate, config, "")
	promoted, err := PromotePendingPin(pins, newIdentity.Fingerprint)
	if err != nil {
		t.Fatalf("promote pending pin: %v", err)
	}
	if len(promoted) != 1 || promoted[0] != newIdentity.Fingerprint {
		t.Fatal("promotion retained the old fingerprint")
	}
	promotedConfig, err := NewClientConfig("https://localhost", promoted)
	if err != nil {
		t.Fatal(err)
	}
	checkClient(t, newIdentity.Certificate, promotedConfig, "")
	checkClient(t, oldIdentity.Certificate, promotedConfig, "fingerprint is not pinned")
}

func checkClient(t *testing.T, cert tls.Certificate, client *tls.Config, want string) {
	t.Helper()
	server := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
	clientErr, serverErr := handshake(t, server, client)
	if want == "" {
		if clientErr != nil || serverErr != nil {
			t.Fatalf("TLS handshake: client=%v, server=%v", clientErr, serverErr)
		}
		return
	}
	if clientErr == nil || !strings.Contains(clientErr.Error(), want) ||
		serverErr == nil || !strings.Contains(serverErr.Error(), "remote error: tls: bad certificate") {
		t.Fatalf("expected client rejection %q: client=%v, server=%v", want, clientErr, serverErr)
	}
}

type certificateTestOptions struct {
	hostnames []string
	notBefore time.Time
	notAfter  time.Time
}

func selfSignedCertificate(
	t *testing.T,
	options certificateTestOptions,
) tls.Certificate {
	t.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(
			1,
		), Subject: pkix.Name{CommonName: options.hostnames[0]},
		DNSNames: options.hostnames, NotBefore: options.notBefore, NotAfter: options.notAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(
		rand.Reader,
		template,
		template,
		publicKey,
		privateKey,
	)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: privateKey}
}

func certificateSignedByOtherKey(
	t *testing.T,
	hostname string,
) tls.Certificate {
	t.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	_, signingKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate signing key: %v", err)
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: hostname},
		DNSNames: []string{
			hostname,
		}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(
		rand.Reader,
		template,
		template,
		publicKey,
		signingKey,
	)
	if err != nil {
		t.Fatalf("create certificate signed by other key: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: privateKey}
}
