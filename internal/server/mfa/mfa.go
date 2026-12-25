// Package mfa is the vocabulary of the second factors of a password sign-in
// (ADR 0143) and the algorithms of the methods that need no stored state
// beyond a secret. It is a leaf package: the store keeps the factors, the
// API turns them into requests and answers, and both name a method only
// through this package.
//
// Methods is the single list of the methods this server supports. A new
// method is added here, with its verification in the store
// (TenantStore.VerifyMFA dispatches on it) and its enrollment routes in the
// API; the console renders the methods the server sends and decides none
// itself.
package mfa

// Method names a kind of second factor. It is stored in mfa_factors.method
// and sent on the wire as is.
type Method string

const (
	// MethodTOTP is a time-based one-time password (RFC 6238) from an
	// authenticator app.
	MethodTOTP Method = "totp"
)

// methods are the supported methods, in the order a sign-in offers them.
var methods = []Method{MethodTOTP}

// Methods returns the supported methods, in the order a sign-in offers them.
func Methods() []Method { return append([]Method(nil), methods...) }

// Known reports whether m is a supported method.
func Known(m Method) bool {
	for _, each := range methods {
		if each == m {
			return true
		}
	}
	return false
}

// Ordered returns the supported methods among have, in the order of
// Methods, each once; an unknown method is left out.
func Ordered(have []Method) []Method {
	out := []Method{}
	for _, m := range methods {
		for _, h := range have {
			if h == m {
				out = append(out, m)
				break
			}
		}
	}
	return out
}
