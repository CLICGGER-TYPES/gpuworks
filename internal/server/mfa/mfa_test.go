package mfa

import (
	"fmt"
	"testing"
)

func TestMethodsAreKnownAndOrdered(t *testing.T) {
	for _, m := range Methods() {
		if !Known(m) {
			t.Errorf("%q is listed but not known", m)
		}
	}
	if Known("sms") || Known("") {
		t.Error("an unlisted method is known")
	}
	if got := fmt.Sprint(Ordered([]Method{"sms", MethodTOTP, MethodTOTP})); got != "[totp]" {
		t.Errorf("Ordered = %s, want [totp]", got)
	}
	if got := Ordered(nil); got == nil || len(got) != 0 {
		t.Errorf("Ordered(nil) = %#v, want an empty, non-nil list", got)
	}
	ms := Methods()
	ms[0] = "changed"
	if Methods()[0] != MethodTOTP {
		t.Error("Methods hands out its own list")
	}
}
