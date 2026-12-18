package local

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
)

// healthChallengeParam names the /healthz query parameter a caller puts a
// random challenge in. The receiver answers it with healthProof, so the caller
// can tell its receiver from another process that took the port after the
// receiver exited.
const healthChallengeParam = "challenge"

// maxHealthChallenge caps the challenge the receiver signs. endpointAlive sends
// 26 characters.
const maxHealthChallenge = 128

// newHealthKey returns the secret a receiver records in its status file. The
// status file is readable by its owner only, so the key never leaves the
// user's account: /healthz returns an HMAC of a challenge with it, never the
// key itself.
func newHealthKey() string { return rand.Text() }

// healthProof is the HMAC-SHA256 of challenge under key, hex encoded.
func healthProof(key, challenge string) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(challenge))
	return hex.EncodeToString(mac.Sum(nil))
}
