package seed

import (
	"slices"
	"strings"
	"testing"
)

// A template that needs another --ulimit or --security-opt has to run on
// Kubernetes too, where a pod states only some of them: before adding one
// here, check what the driver makes of it
// (internal/agent/runtime/kube/podspec_security.go).
func TestBuiltinSecurityOptionsHaveAPodEquivalent(t *testing.T) {
	catalog, err := Catalog()
	if err != nil {
		t.Fatal(err)
	}
	var stated []string
	for _, model := range catalog.Models {
		for _, spec := range model.Specs {
			args := strings.Fields(strings.Join(spec.DockerArgs, " "))
			for i, arg := range args {
				option, value, inline := strings.Cut(arg, "=")
				if option != "--ulimit" && option != "--security-opt" && option != "--privileged" {
					continue
				}
				if !inline && i+1 < len(args) {
					value = args[i+1]
				}
				if form := option + "=" + value; !slices.Contains(stated, form) {
					stated = append(stated, form)
				}
			}
		}
	}
	if want := []string{"--security-opt=seccomp=unconfined"}; !slices.Equal(stated, want) {
		t.Errorf("built-in templates state %q, want %q", stated, want)
	}
}
