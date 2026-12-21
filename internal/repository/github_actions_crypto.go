package repository

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"

	"golang.org/x/crypto/blake2b"
	"golang.org/x/crypto/nacl/box"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// sealBoxSecret encrypts plaintext with the repo's libsodium public key using
// the crypto_box_seal construction (ephemeral keypair + blake2b-derived nonce).
// GitHub requires this for Actions secrets. Output is base64(epk || sealed).
//
// Construction (libsodium crypto_box_seal):
//   - ephemeral keypair (epk, esk) via box.GenerateKey
//   - nonce = blake2b-512(epk || pk) truncated to 24 bytes
//   - sealed = box.SealAfterPrecomputation with shared key from (esk, pk)
//   - output = epk || sealed
func sealBoxSecret(publicKeyB64, plaintext string) (string, error) {
	pkRaw, err := base64.StdEncoding.DecodeString(publicKeyB64)
	if err != nil {
		return "", fmt.Errorf("%w: decode public key: %v", domain.ErrValidation, err)
	}
	if len(pkRaw) != 32 {
		return "", fmt.Errorf("%w: public key must be 32 bytes, got %d", domain.ErrValidation, len(pkRaw))
	}
	var pk [32]byte
	copy(pk[:], pkRaw)

	epk, esk, err := box.GenerateKey(rand.Reader)
	if err != nil {
		return "", fmt.Errorf("generate ephemeral key: %w", err)
	}

	// nonce = blake2b-512(epk || pk)[:24]
	h, err := blake2b.New512(nil)
	if err != nil {
		return "", fmt.Errorf("blake2b init: %w", err)
	}
	h.Write(epk[:])
	h.Write(pk[:])
	sum := h.Sum(nil)
	var nonce [24]byte
	copy(nonce[:], sum[:24])

	var sharedKey [32]byte
	box.Precompute(&sharedKey, &pk, esk)

	sealed := box.SealAfterPrecomputation(nil, []byte(plaintext), &nonce, &sharedKey)
	out := make([]byte, 0, 32+len(sealed))
	out = append(out, epk[:]...)
	out = append(out, sealed...)
	return base64.StdEncoding.EncodeToString(out), nil
}
