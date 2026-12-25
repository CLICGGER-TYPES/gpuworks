#include <dlfcn.h>
#include <stddef.h>
#include <stdio.h>
#include <string.h>

#define MIB (1024UL * 1024)

#ifdef DRIVER
int hgCtxGetDevice(int *device) {
    *device = 0;
    return 0;
}

int hgDeviceTotalMem_v2(size_t *bytes, int device) {
    *bytes = 96 * 1024 * MIB;
    return device != 0;
}

int hgMemGetInfo_v2(size_t *available, size_t *total) {
    *available = *total = 96 * 1024 * MIB;
    return 0;
}

int hgMemAlloc_v2(unsigned long long *ptr, size_t bytes) {
    *ptr = bytes;
    return 0;
}
#else
// The SDK resolves these on a private driver handle, not the global scope.
int main(int argc, char **argv) {
    int physical = argc > 1 && strcmp(argv[1], "expect-physical-card") == 0;
    const char *library = argc > 1 && !physical ? "libhggc.so.1" : "libhggc.so";
    void *driver = dlopen(library, RTLD_NOW | RTLD_LOCAL);
    if (!driver) return 1;
    int (*capacity)(size_t *, int) = dlsym(driver, "hgDeviceTotalMem_v2");
    int (*info)(size_t *, size_t *) = dlsym(driver, "hgMemGetInfo_v2");
    int (*alloc)(unsigned long long *, size_t) = dlsym(driver, "hgMemAlloc_v2");
    if (!capacity || !info || !alloc || dlsym(driver, "hgMissing")) return 2;
    size_t size = 0, available = 0, total = 0;
    if (capacity(&size, 0) || info(&available, &total)) return 3;
    printf("capacity=%zu total=%zu free=%zu\n", size, total, available);
    size_t expected = (physical ? 96 : 8) * 1024 * MIB;
    if (size != expected || total != expected || available != expected) return 4;
    if (physical) return 0;
    unsigned long long ptr;
    if (alloc(&ptr, 256 * MIB) || info(&available, &total)) return 5;
    if (available != size - 256 * MIB || total != size) return 6;
    if (alloc(&ptr, size) == 0) return 7;
    return 0;
}
#endif
