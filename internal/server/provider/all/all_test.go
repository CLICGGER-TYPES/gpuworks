package all_test

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/server/provider"
	_ "gpuworks.ai/gpuworks/internal/server/provider/all"
)

// A kind states a billing currency exactly when it reports instance prices: a
// currency beside a price that was never read makes the 0 look like the price.
// The known priced kinds bill in CNY or USD; the display formats from this,
// not from the locale.
func TestProviderBillingCurrencies(t *testing.T) {
	want := map[string]string{
		"autodl": "CNY", "compshare": "CNY",
		"vast": "USD", "runpod": "USD", "digitalocean": "USD",
	}
	seen := map[string]bool{}
	for _, info := range provider.KindInfos() {
		if info.Capabilities.HasPricing && info.Capabilities.BillingCurrency == "" {
			t.Errorf("%s reports pricing without a billing currency", info.Kind)
		}
		if !info.Capabilities.HasPricing && info.Capabilities.BillingCurrency != "" {
			t.Errorf("%s states billing currency %q but reports no prices", info.Kind, info.Capabilities.BillingCurrency)
		}
		currency, ok := want[info.Kind]
		if !ok {
			continue
		}
		seen[info.Kind] = true
		if info.Capabilities.BillingCurrency != currency {
			t.Errorf("%s billing currency = %q, want %q", info.Kind, info.Capabilities.BillingCurrency, currency)
		}
	}
	for kind := range want {
		if !seen[kind] {
			t.Errorf("provider %s is not registered", kind)
		}
	}
}

// A kind says it connects Kubernetes exactly when its driver lists managed
// clusters, Slurm exactly when it lists HPC clusters, and instances exactly
// when it lists those: the dictionary and the drivers are written apart and
// must agree.
func TestKindResourcesMatchWhatTheDriversCanList(t *testing.T) {
	infos := provider.KindInfos()
	if len(infos) == 0 {
		t.Fatal("no provider driver is registered")
	}
	for _, info := range infos {
		kubernetes, slurm, instances := false, false, false
		for _, r := range info.Resources {
			switch r.Type {
			case provider.ResourceKubernetes:
				kubernetes = true
			case provider.ResourceSlurm:
				slurm = true
			default:
				instances = true
			}
		}
		if kubernetes != info.CanListClusters {
			t.Errorf("%s: declares Kubernetes = %v, driver lists clusters = %v", info.Kind, kubernetes, info.CanListClusters)
		}
		if slurm != info.CanListHPCClusters {
			t.Errorf("%s: declares Slurm = %v, driver lists HPC clusters = %v", info.Kind, slurm, info.CanListHPCClusters)
		}
		if instances != info.Capabilities.CanListInstances {
			t.Errorf("%s: declares an instance resource = %v, driver lists instances = %v", info.Kind, instances, info.Capabilities.CanListInstances)
		}
	}
}
