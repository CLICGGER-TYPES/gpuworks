package deploy

import "strings"

// vllmRequestMetricsSince is the first vLLM release whose server accepts
// --enable-per-request-metrics; an older one refuses to start on the unknown
// flag.
const vllmRequestMetricsSince = "0.25.0"

// vllmAcceptsRequestMetrics reports whether the switch's default may turn on
// --enable-per-request-metrics: the image is known to run a vLLM release that
// has it, and no argument layer turns the statistics it reads off
// (--disable-log-stats, which vLLM refuses to combine with it). An image whose
// version nobody recorded gets no default: a default must not stop an image
// from starting. A fork's own numbering (1Cat-vLLM's "1cat1.5.1", the version
// of the V100 runner) is not a vLLM release either: it does not start with
// major.minor, and comparing its digits with vLLM's would read 1.5.1 as newer
// than 0.25.0. A deployer who turns the switch on gets the flag anyway.
func vllmAcceptsRequestMetrics(version string, layers ...[]string) bool {
	// Recognize the release first, as vllmAcceptsContextAuto does.
	match := imageTagLeadVersion.FindStringSubmatch(strings.ToLower(strings.TrimSpace(version)))
	if match == nil || compareVersion(match[1], vllmRequestMetricsSince) < 0 {
		return false
	}
	for _, layer := range layers {
		if flagSet(layer)["--disable-log-stats"] {
			return false
		}
	}
	return true
}
