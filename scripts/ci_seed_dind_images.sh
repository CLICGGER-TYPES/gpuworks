#!/usr/bin/env bash
# ci_seed_dind_images.sh <dind-container> <image>...
#
# Seeds the fixture base images into a CI job's isolated DinD daemon before
# the L2/L3 suites run. The fixtures expect the images to be present already:
# a pull inside a test prints progress lines that corrupt the container ID
# `docker run -d` is read for.
#
# Each image is imported from the runner's own Docker daemon when it has the
# image (docker save | docker load), so a runner that keeps images does not
# contact a registry at all. Otherwise the DinD daemon pulls it, retrying with
# a doubling backoff: an anonymous Docker Hub pull fails now and then with 429
# Too Many Requests or a TLS handshake timeout to auth.docker.io, and that
# failed the job before any test ran. An image that still cannot be pulled
# fails the job, naming the image and the last error; no fixture is skipped.
#
# GPUWORKS_SEED_PULL_ATTEMPTS (default 4) is the number of pulls per image,
# GPUWORKS_SEED_PULL_BACKOFF_SECONDS (default 10) the wait before the second
# one, doubled before each further one.
set -uo pipefail

if [ "$#" -lt 2 ]; then
	echo "usage: $0 <dind-container> <image>..." >&2
	exit 2
fi
dind=$1
shift
attempts=${GPUWORKS_SEED_PULL_ATTEMPTS:-4}
backoff=${GPUWORKS_SEED_PULL_BACKOFF_SECONDS:-10}

import_from_runner() {
	local image=$1
	docker image inspect "$image" >/dev/null 2>&1 || return 1
	echo "seed $image: importing from the runner's Docker daemon"
	if docker save "$image" | docker exec -i "$dind" docker load -q; then
		return 0
	fi
	echo "seed $image: import from the runner's Docker daemon failed, pulling instead" >&2
	return 1
}

pull_with_retry() {
	local image=$1 attempt=1 delay=$backoff output
	while :; do
		if output=$(docker exec "$dind" docker pull -q "$image" 2>&1); then
			echo "seed $image: pulled on attempt $attempt/$attempts"
			return 0
		fi
		echo "seed $image: pull attempt $attempt/$attempts failed: $output" >&2
		if [ "$attempt" -ge "$attempts" ]; then
			echo "seed $image: giving up after $attempts attempts; last error: $output" >&2
			return 1
		fi
		echo "seed $image: retrying in ${delay}s" >&2
		sleep "$delay"
		attempt=$((attempt + 1))
		delay=$((delay * 2))
	done
}

for image in "$@"; do
	if ! import_from_runner "$image"; then
		pull_with_retry "$image" || exit 1
	fi
	# Whichever way it came in, the suite needs it under this exact name.
	if ! docker exec "$dind" docker image inspect "$image" >/dev/null 2>&1; then
		echo "seed $image: not present in the DinD daemon after seeding" >&2
		exit 1
	fi
done
