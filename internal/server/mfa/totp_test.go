package mfa

import (
	"encoding/base32"
	"net/url"
	"strings"
	"testing"
	"time"
)

// rfc6238Secret is the SHA-1 seed of RFC 6238 appendix B,
// "12345678901234567890", in base32.
var rfc6238Secret = base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString([]byte("12345678901234567890"))

// The codes are RFC 6238 appendix B's SHA-1 vectors cut to six digits, as an
// authenticator app shows them.
func TestTOTPCodeMatchesRFC6238Vectors(t *testing.T) {
	for _, tc := range []struct {
		unix int64
		want string // the last six of the RFC's eight digits
	}{
		{59, "287082"},
		{1111111109, "081804"},
		{1111111111, "050471"},
		{1234567890, "005924"},
		{2000000000, "279037"},
		{20000000000, "353130"},
	} {
		got, err := TOTPCode(rfc6238Secret, TOTPStep(time.Unix(tc.unix, 0)))
		if err != nil || got != tc.want {
			t.Errorf("TOTPCode at %d = %q, %v; want %q", tc.unix, got, err, tc.want)
		}
	}
}

func TestMatchTOTPAcceptsTheNeighbouringStepsOnlyOnce(t *testing.T) {
	now := time.Unix(1111111111, 0)
	step := TOTPStep(now)
	code := func(s int64) string {
		c, err := TOTPCode(rfc6238Secret, s)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	for _, s := range []int64{step - 1, step, step + 1} {
		if got, ok := MatchTOTP(rfc6238Secret, code(s), now, 0); !ok || got != s {
			t.Errorf("step %d (now %d) = %d, %v; want accepted", s, step, got, ok)
		}
	}
	for _, s := range []int64{step - 2, step + 2} {
		if _, ok := MatchTOTP(rfc6238Secret, code(s), now, 0); ok {
			t.Errorf("step %d (now %d) accepted, want refused", s, step)
		}
	}
	// A code whose step was already used, or an earlier one, is refused.
	if _, ok := MatchTOTP(rfc6238Secret, code(step), now, step); ok {
		t.Error("the code of the last accepted step was accepted again")
	}
	if _, ok := MatchTOTP(rfc6238Secret, code(step-1), now, step); ok {
		t.Error("a code older than the last accepted step was accepted")
	}
	if got, ok := MatchTOTP(rfc6238Secret, code(step+1), now, step); !ok || got != step+1 {
		t.Errorf("the next step's code after the last accepted = %d, %v; want accepted", got, ok)
	}
	// People type spaces; anything else that is not six digits is refused.
	c := code(step)
	if _, ok := MatchTOTP(rfc6238Secret, c[:3]+" "+c[3:], now, 0); !ok {
		t.Error("a code with a space in the middle was refused")
	}
	for _, bad := range []string{"", "12345", "1234567", "abcdef", c + "0"} {
		if _, ok := MatchTOTP(rfc6238Secret, bad, now, 0); ok {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, ok := MatchTOTP("not base32!", c, now, 0); ok {
		t.Error("a code was accepted against a broken secret")
	}
}

func TestNewTOTPSecretIsRandomBase32(t *testing.T) {
	a, err := NewTOTPSecret()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := NewTOTPSecret()
	if a == b || len(a) != 32 || strings.ContainsAny(a, "=") {
		t.Fatalf("secrets %q, %q: want two different 32-character unpadded base32 strings", a, b)
	}
	if _, err := TOTPCode(a, 1); err != nil {
		t.Fatalf("a new secret does not decode: %v", err)
	}
}

func TestTOTPURI(t *testing.T) {
	got := TOTPURI("GPU Works", "alice@corp", "JBSWY3DPEHPK3PXP")
	u, err := url.Parse(got)
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme != "otpauth" || u.Host != "totp" || u.Path != "/GPU Works:alice@corp" {
		t.Fatalf("URI %q: scheme %q host %q path %q", got, u.Scheme, u.Host, u.Path)
	}
	q := u.Query()
	for k, want := range map[string]string{"secret": "JBSWY3DPEHPK3PXP", "issuer": "GPU Works", "algorithm": "SHA1", "digits": "6", "period": "30"} {
		if q.Get(k) != want {
			t.Errorf("%s = %q, want %q (URI %q)", k, q.Get(k), want, got)
		}
	}
}
