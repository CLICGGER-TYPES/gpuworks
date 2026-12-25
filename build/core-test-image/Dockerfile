ARG GO_IMAGE=golang:1.26.12@sha256:5f240956f965ebed294243ca174e775f8357e25d3a7bce8923d69c0909b08f7f
FROM ${GO_IMAGE}
ARG DEBIAN_MIRROR=deb.debian.org

# core-test runs on linux/amd64. Match the ShellCheck version on the GitHub runner.
RUN set -eu; \
    curl -fsSL --retry 2 --connect-timeout 8 --max-time 45 \
        "https://${DEBIAN_MIRROR}/debian/pool/main/s/shellcheck/shellcheck_0.9.0-1_amd64.deb" \
        -o /tmp/shellcheck.deb; \
    echo '8c40f8a4ecccf3d746b933853972f1cd1be6df84fc5977d0137269d4debefa4f  /tmp/shellcheck.deb' | sha256sum -c -; \
    dpkg -i /tmp/shellcheck.deb; \
    rm /tmp/shellcheck.deb; \
    shellcheck --version
