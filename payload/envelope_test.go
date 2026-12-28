package agentpayload

import (
	"crypto/ed25519"
	"testing"

	"github.com/DeveloperDurp/durpdeploy-agent/transport"
)

func TestEnvelope_opensOnlyForRecipientAndDeployment(t *testing.T) {
	// Given
	recipient := testIdentity(t)
	other := testIdentity(t)
	plaintext := []byte(`{"deployment_id":42,"variables":[{"value":"secret"}]}`)
	public, err := recipientPublicKey(recipient.Certificate.Certificate[0])
	if err != nil {
		t.Fatalf("convert recipient public key: %v", err)
	}
	private, err := x25519PrivateKey(recipient)
	if err != nil {
		t.Fatalf("convert recipient private key: %v", err)
	}
	if string(public.Bytes()) != string(private.PublicKey().Bytes()) {
		t.Fatal("converted Ed25519 public and private keys differ")
	}
	envelope, err := Seal(recipient.Certificate.Certificate[0], 42, plaintext)
	if err != nil {
		t.Fatalf("seal envelope: %v", err)
	}

	// When
	decoded, err := Open(recipient, 42, envelope)

	// Then
	if err != nil || string(decoded) != string(plaintext) {
		t.Fatalf("open envelope = %q, %v", decoded, err)
	}
	if _, err := Open(other, 42, envelope); err == nil {
		t.Fatal("different identity opened envelope")
	}
	if _, err := Open(recipient, 43, envelope); err == nil {
		t.Fatal("different deployment opened envelope")
	}
	if data, err := Open(recipient, 42, envelope[:len(envelope)-1]); err == nil || data != nil {
		t.Fatal("truncated envelope accepted")
	}
	checkModifiedCiphertext(t, recipient, envelope)
}

func testIdentity(t *testing.T) agenttls.Identity {
	t.Helper()
	identity, err := agenttls.LoadOrCreate(t.TempDir(), "https://127.0.0.1")
	if err != nil {
		t.Fatalf("create identity: %v", err)
	}
	return identity
}

func TestOpen_rejects_short_identity_keys(t *testing.T) {
	recipient := testIdentity(t)
	encoded, err := Seal(recipient.Certificate.Certificate[0], 42, []byte("payload"))
	if err != nil {
		t.Fatal(err)
	}
	private := recipient.Certificate.PrivateKey.(ed25519.PrivateKey)
	for _, size := range []int{ed25519.PrivateKeySize - 1, ed25519.SeedSize, 0} {
		recipient.Certificate.PrivateKey = private[:size:size]
		if data, err := Open(recipient, 42, encoded); err == nil || data != nil {
			t.Errorf("accepted %d-byte identity key", size)
		}
	}
}
