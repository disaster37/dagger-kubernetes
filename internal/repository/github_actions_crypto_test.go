package repository

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"testing"

	"golang.org/x/crypto/blake2b"
	"golang.org/x/crypto/nacl/box"
)

func TestSealBoxSecret(t *testing.T) {
	// Generate a recipient keypair (simulating the repo's Actions public key).
	pk, sk, err := box.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pkB64 := base64.StdEncoding.EncodeToString(pk[:])

	t.Run("round trip", func(t *testing.T) {
		plaintext := "super-secret-token-value"
		encrypted, err := sealBoxSecret(pkB64, plaintext)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := base64.StdEncoding.DecodeString(encrypted)
		if err != nil {
			t.Fatal(err)
		}
		// Output = epk (32 bytes) || sealed.
		if len(raw) <= 32 {
			t.Fatalf("encrypted output too short: %d bytes", len(raw))
		}
		var epk [32]byte
		copy(epk[:], raw[:32])
		sealed := raw[32:]

		// Decrypt using the libsodium crypto_box_seal_open construction:
		// nonce = blake2b-512(epk || pk)[:24], then box.OpenAfterPrecomputation.
		decrypted, err := openSealBoxForTest(&epk, pk, sk, sealed)
		if err != nil {
			t.Fatal(err)
		}
		if string(decrypted) != plaintext {
			t.Errorf("decrypted = %q, want %q", decrypted, plaintext)
		}
	})

	t.Run("invalid base64 key", func(t *testing.T) {
		if _, err := sealBoxSecret("not-valid-base64!!!", "secret"); err == nil {
			t.Fatal("expected error for invalid base64 key")
		}
	})

	t.Run("wrong key length", func(t *testing.T) {
		short := base64.StdEncoding.EncodeToString([]byte("short"))
		if _, err := sealBoxSecret(short, "secret"); err == nil {
			t.Fatal("expected error for wrong key length")
		}
	})

	t.Run("different plaintexts produce different ciphertexts", func(t *testing.T) {
		a, err := sealBoxSecret(pkB64, "secret-a")
		if err != nil {
			t.Fatal(err)
		}
		b, err := sealBoxSecret(pkB64, "secret-b")
		if err != nil {
			t.Fatal(err)
		}
		if a == b {
			t.Fatal("same plaintext should produce different ciphertexts (ephemeral key)")
		}
	})
}

// openSealBoxForTest decrypts a crypto_box_seal output for test verification.
func openSealBoxForTest(epk, pk, sk *[32]byte, sealed []byte) ([]byte, error) {
	// nonce = blake2b-512(epk || pk)[:24]
	h, _ := blake2b.New512(nil)
	h.Write(epk[:])
	h.Write(pk[:])
	sum := h.Sum(nil)
	var nonce [24]byte
	copy(nonce[:], sum[:24])

	var sharedKey [32]byte
	box.Precompute(&sharedKey, epk, sk)
	plaintext, ok := box.OpenAfterPrecomputation(nil, sealed, &nonce, &sharedKey)
	if !ok {
		return nil, fmt.Errorf("decryption failed")
	}
	return plaintext, nil
}
