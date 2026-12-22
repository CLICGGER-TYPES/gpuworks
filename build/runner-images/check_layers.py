"""Check layer download sizes with skopeo, using the publisher's manifest rules."""
import argparse
import hashlib
import os
import subprocess
import sys

import publish


class SkopeoRegistry:
    """Read raw manifests using the same registry access as push.sh."""

    def __init__(self, host, insecure=False):
        # skopeo resolves credentials and mirrors by image name, not API endpoint.
        self.host = "docker.io" if host == "registry-1.docker.io" else host
        self.command = [os.environ.get("SKOPEO", "skopeo"), "inspect", "--raw"]
        if insecure:
            self.command.append("--tls-verify=false")

    def get_manifest(self, repo, ref, accept=None):
        # skopeo negotiates the media type; --raw preserves indexes and layer sizes.
        sep = "@" if ":" in ref else ":"
        image = "docker://%s/%s%s%s" % (self.host, repo, sep, ref)
        try:
            body = subprocess.check_output(self.command + [image], stderr=subprocess.PIPE, timeout=20)
        except subprocess.CalledProcessError as exc:
            detail = (exc.stderr or b"")[-1024:].decode("utf-8", "replace").strip()
            raise publish.PublishError("cannot inspect %s (exit %d): %s" % (image, exc.returncode, detail))
        except (OSError, subprocess.SubprocessError) as exc:
            raise publish.PublishError("cannot inspect %s (%s)" % (image, type(exc).__name__))
        return "sha256:" + hashlib.sha256(body).hexdigest(), body, ""


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("image", help="registry/repository:tag")
    parser.add_argument("--src-insecure", action="store_true")
    group = parser.add_mutually_exclusive_group()
    group.add_argument("--base", help="skip layers inherited from this base image")
    group.add_argument("--matrix", help="look up the base image by tag")
    args = parser.parse_args()
    host, repo, tag = publish.split_ref(args.image)
    source = SkopeoRegistry(host, args.src_insecure)
    _, _, platforms = publish.load_platforms(source, repo, tag)
    base = args.base
    if args.matrix and os.path.exists(args.matrix):
        base = (publish.matrix_entry(args.matrix, tag) or {}).get("base")
    inherited = publish.base_layer_sets(base, platforms, SkopeoRegistry)[2] if base else {}
    publish.warn_large_layers(args.image, platforms, inherited)


if __name__ == "__main__":
    try:
        main()
    except (publish.PublishError, OSError, ValueError, KeyError) as exc:
        sys.exit("layer check failed: %s" % exc)
