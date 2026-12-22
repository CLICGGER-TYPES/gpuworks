# Ryzen AI Max+ 395 KFD fixture

The KFD topology and public bank properties were captured on 2026-12-02 on
a Ryzen AI Max+ 395 (`gfx1151`) running with firmware UMA carveout level 7.
`kfd-node` is the GPU topology node's `properties` output. `kfd-bank` is
the single public bank's `mem_banks/0/properties` output.

The 2026-12-02 hardware preflight measured 64 GiB through HIP and found
that the bank matched the 64 GiB VRAM counter. The separate GTT total was
48 GiB. The preflight's five bank property lines match `kfd-bank` byte for byte.
