package sharing

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
)

// Invitation and friend codes are bearer values: only their SHA-256 digest is stored. The
// alphabet omits characters that are easy to misread when a code is typed from one device to
// another.
const codeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// ErrCodeGeneration is returned when the operating system random source fails. Codes must
// never fall back to a time-based or math/rand source.
var ErrCodeGeneration = errors.New("sharing: secure random source unavailable")

// NewInvitationCode returns a displayable code in ANM-XXXX-XXXX form.
func NewInvitationCode() (string, error) {
	body, err := randomChars(8)
	if err != nil {
		return "", err
	}
	return "ANM-" + body[:4] + "-" + body[4:], nil
}

// NewFriendCode returns a shorter code users can search for or read aloud.
func NewFriendCode() (string, error) {
	body, err := randomChars(8)
	if err != nil {
		return "", err
	}
	return "FR-" + body, nil
}

func randomChars(n int) (string, error) {
	out := make([]byte, 0, n)
	// Rejection sampling keeps every symbol exactly equally likely. Read in small batches so a
	// rare rejection cannot spin on one exhausted buffer slot.
	buf := make([]byte, 32)
	for len(out) < n {
		if _, err := rand.Read(buf); err != nil {
			return "", ErrCodeGeneration
		}
		for _, raw := range buf {
			if int(raw) >= 256-(256%len(codeAlphabet)) {
				continue
			}
			out = append(out, codeAlphabet[int(raw)%len(codeAlphabet)])
			if len(out) == n {
				break
			}
		}
	}
	return string(out), nil
}

// NormalizeCode canonicalizes user-entered codes so a lowercase or spaced paste still works.
func NormalizeCode(raw string) string {
	compact := strings.ToUpper(strings.Join(strings.Fields(raw), ""))
	return strings.ReplaceAll(compact, "-", "")
}

// HashCode is the only representation persisted for an invitation.
func HashCode(raw string) string {
	sum := sha256.Sum256([]byte(NormalizeCode(raw)))
	return hex.EncodeToString(sum[:])
}
