package mfa

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Time-based one-time passwords (RFC 6238) for the second factor of a
// password sign-in (ADR 0143): HMAC-SHA1, six digits, 30-second steps, the
// parameters every authenticator app reads from an otpauth:// URI without
// asking.
const (
	TOTPDigits = 6
	TOTPPeriod = 30 * time.Second
	// totpSkew is how many steps before and after the current one a code
	// is still accepted, for a phone whose clock is a little off.
	totpSkew = 1
	// totpSecretBytes is the length of a new shared secret: 160 bits, the
	// HMAC-SHA1 block RFC 4226 recommends.
	totpSecretBytes = 20
)

var totpEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// ErrTOTPSecretInvalid: a shared secret is not base32 or is too short.
var ErrTOTPSecretInvalid = errors.New("invalid TOTP secret")

// NewTOTPSecret returns a new random shared secret, base32 without padding
// as authenticator apps take it.
func NewTOTPSecret() (string, error) {
	raw := make([]byte, totpSecretBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return totpEncoding.EncodeToString(raw), nil
}

func decodeTOTPSecret(secret string) ([]byte, error) {
	raw, err := totpEncoding.DecodeString(strings.ToUpper(strings.TrimRight(secret, "=")))
	if err != nil || len(raw) < 10 {
		return nil, ErrTOTPSecretInvalid
	}
	return raw, nil
}

// TOTPStep is the step now falls in.
func TOTPStep(now time.Time) int64 {
	return now.Unix() / int64(TOTPPeriod/time.Second)
}

// TOTPCode is the code of secret for step.
func TOTPCode(secret string, step int64) (string, error) {
	key, err := decodeTOTPSecret(secret)
	if err != nil {
		return "", err
	}
	return totpCode(key, step), nil
}

func totpCode(key []byte, step int64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(step))
	mac := hmac.New(sha1.New, key)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	value := binary.BigEndian.Uint32(sum[offset:offset+4]) & 0x7fffffff
	return fmt.Sprintf("%0*d", TOTPDigits, value%1_000_000)
}

// NormalizeTOTPCode drops the spaces and dashes people type or paste into a
// code ("123 456"); what is left must be TOTPDigits digits to be a code.
func NormalizeTOTPCode(code string) string {
	return strings.Map(func(r rune) rune {
		if r == ' ' || r == '-' {
			return -1
		}
		return r
	}, strings.TrimSpace(code))
}

// MatchTOTP finds code among the codes of secret from one step before now to
// one step after it, taking only steps later than after: the step of the
// last code accepted, so no code is accepted twice. It returns the step that
// matched. Every candidate is compared in constant time.
func MatchTOTP(secret, code string, now time.Time, after int64) (int64, bool) {
	code = NormalizeTOTPCode(code)
	if len(code) != TOTPDigits {
		return 0, false
	}
	key, err := decodeTOTPSecret(secret)
	if err != nil {
		return 0, false
	}
	current := TOTPStep(now)
	var matched int64
	found := 0
	for step := current - totpSkew; step <= current+totpSkew; step++ {
		eq := subtle.ConstantTimeCompare([]byte(totpCode(key, step)), []byte(code))
		if eq == 1 && step > after && found == 0 {
			matched, found = step, 1
		}
	}
	return matched, found == 1
}

// TOTPURI is the otpauth:// URI an authenticator app scans to add the
// account: issuer is the product, account the username.
func TOTPURI(issuer, account, secret string) string {
	label := url.PathEscape(issuer) + ":" + url.PathEscape(account)
	q := url.Values{}
	q.Set("secret", secret)
	q.Set("issuer", issuer)
	q.Set("algorithm", "SHA1")
	q.Set("digits", fmt.Sprint(TOTPDigits))
	q.Set("period", fmt.Sprint(int(TOTPPeriod/time.Second)))
	return "otpauth://totp/" + label + "?" + q.Encode()
}
