package engines

import "strings"

// L2ReloadKnownBroken reports whether a runner is affected by GWKS-426.
// These published 910B builds reload ModelSlim weights outside the worker's
// active vLLM configuration. Even where entering L2 works, waking may fail
// after partially allocating the weights. Use exact published revisions so a
// rebuilt runner can be used on its own immutable tag.
func L2ReloadKnownBroken(image, imageID string) bool {
	ref, digest, _ := strings.Cut(strings.TrimSpace(image), "@")
	if brokenL2RunnerDigest(digest) || brokenL2RunnerDigest(imageID) {
		return true
	}
	colon := strings.LastIndexByte(ref, ':')
	if colon < 0 {
		return false
	}
	repo, tag := ref[:colon], ref[colon+1:]
	if repo != "gpuworks/gpuworks-runner" && !strings.HasSuffix(repo, "/gpuworks/gpuworks-runner") {
		return false
	}
	switch tag {
	case "cann9.1-910b-vllm0.26.0rc1", "cann9.1-910b-vllm0.26.0rc1-r2",
		"cann9.2-910b-vllm0.30.0rc2", "cann9.2-910b-vllm0.30.0rc2-r1",
		"cann9.2-910b-vllm0.32.0rc1", "cann9.2-910b-vllm0.32.0rc1-r1",
		"cann9.2-910b-vllm0.32.0rc1-r1-amd64", "cann9.2-910b-vllm0.32.0rc1-r1-arm64":
		return true
	default:
		return false
	}
}

// Each published Quay index, its amd64 and arm64 manifests, and their
// config digests. The config digest is the runtime image ID even after a
// mirror retags the image under a different name.
func brokenL2RunnerDigest(digest string) bool {
	switch digest {
	// cann9.1-910b-vllm0.26.0rc1-r2
	case "sha256:7f35ff81a5b3ac1c34452d6caad6400134b4641728d163b9b01138a4853b008d",
		"sha256:6013e2cdf347a2b4f99608e2ebfbbf04f0e2f612b000e61eb7dd950443360758",
		"sha256:ea5010ffd7e431d1aaffeb1d708e847be397d21062a97fd4f628e911a8bd18df",
		"sha256:9172599726b811ed8bf2f2a81e3055ac3e0d09bb46cac2557aa7b15234e6dc93",
		"sha256:666d1c1e229550cba649123edbd5a8407e33ef7a2ea24f12c60ae3d3353a78ea",
		// cann9.2-910b-vllm0.30.0rc2-r1
		"sha256:22512c7a8c7670f737072bdc0e5bafd6ff128a81564b86d90751e15311b7d12b",
		"sha256:e71fbb86eea3e6939460baf0a80eb738ee2999d857ad3ad0e300afffa629fe72",
		"sha256:0e6df97922a2af5664801033c264227214e74b2a3f156a7e4f26680974017183",
		"sha256:c640285a575e856bb6785cdc10567ed3d89de13a665f2012c564bb530eb51108",
		"sha256:9b3e61ec2ef9b70ffe5e6843b6053329cc9c42cc14fee9179247d17dafd6421c",
		// cann9.2-910b-vllm0.32.0rc1-r1
		"sha256:955886489dcf9d17b462c9f514feca89b121e74b1bdebe4f88de9360bf775783",
		"sha256:3b45addbffb8884babb45994ff722685bb1ad0a161541106bb5e72b961147794",
		"sha256:69597ae3422ac3925e2b4859b11570ac1d1fbb4359d89c875caf905f7254192f",
		"sha256:c82f2b5963f995ad055b8a3d61719e6952dde2b700c90fbe565a6eabe08d6b16",
		"sha256:8708c4fe525e1d1946cee57f896ae7fb8280a9154144a8861b92f6394b5ed8ab":
		return true
	default:
		return false
	}
}
