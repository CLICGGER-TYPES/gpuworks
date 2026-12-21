// Ascend 950DT, driver 25.6.rc3.1, 2026-12-21. DSMI returns 0xfffe,
// legacy DCMI exports its mapping symbol but cannot initialize, and
// DCMI v2 reports 98304 MiB. Use a distinct v2 ID to catch ID mixups.
#define _GNU_SOURCE
#include <dlfcn.h>
#include <fcntl.h>
#include <limits.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

struct hbm {
    unsigned long long size;
    unsigned int freq;
    unsigned long long usage;
    int temp;
    unsigned int bandwidth;
};

static int mode(const char *name) {
    return strcmp(getenv("FIXTURE"), name) == 0;
}

int dsmi_get_logicid_from_phyid(unsigned int physical, unsigned int *logical) {
    if (physical != 7) return 87;
    *logical = 0;
    return 0;
}

int dsmi_get_phyid_from_logicid(unsigned int logical, unsigned int *physical) {
    if (logical != 0 || mode("DSMI_MAP_ERROR")) return 87;
    *physical = (mode("OTHER_CARD") || mode("OTHER_DSMI")) ? 5 : 7;
    return 0;
}

int dsmi_get_hbm_info(int logical, struct hbm *info) {
    if (logical != 0 || !info || mode("DSMI_ERROR")) return 87;
    if (mode("DSMI_OK") || mode("LEGACY") || mode("OTHER_DSMI")) {
        info->size = 33554432;
        return 0;
    }
    return 0xfffe;
}

int dcmi_init(void) { return -8255; }
int dcmi_get_card_id_device_id_from_phyid(int *card, int *device, unsigned int physical) {
    (void)card;
    (void)device;
    (void)physical;
    return -8255;
}

#ifndef OMIT_V2
static int initialized;
int dcmiv2_init(void) {
    if (mode("DSMI_OK") || mode("DSMI_ERROR") || mode("OTHER_DSMI") || mode("OTHER_CARD") ||
        mode("DISABLED") || mode("NO_CONFIG") || mode("DSMI_MAP_ERROR")) abort();
    if (mode("INIT_ERROR")) return -1;
    if (mode("REENTER")) {
        struct hbm nested = {0};
        if (dsmi_get_hbm_info(0, &nested) != 0xfffe) abort();
    }
    initialized = 1;
    return 0;
}

int dcmiv2_get_dev_id_by_chip_phy_id(int physical, unsigned int *dev) {
    if (!initialized || physical != 7 || mode("MAP_ERROR")) return -1;
    if (mode("EMPTY_ID")) return 0;
    *dev = 3;
    return 0;
}

int dcmiv2_get_chip_phy_id_by_dev_id(int dev, unsigned int *physical) {
    if (!initialized || dev != 3 || mode("REVERSE_ERROR")) return -1;
    *physical = mode("WRONG_CARD") ? 5 : 7;
    return 0;
}

#ifndef OMIT_V2_HBM
int dcmiv2_get_device_hbm_info(int dev, struct hbm *info) {
    if (!initialized || dev != 3) return -1;
    *info = (struct hbm){98304, 4000, 4840, 46, 0};
    if (mode("SMALL_CARD")) *info = (struct hbm){.size = 2048};
    if (mode("HBM_ERROR")) return -1;
    if (mode("ZERO")) *info = (struct hbm){0};
    if (mode("OVERFLOW")) info->size = ULLONG_MAX;
    if (mode("BAD_USAGE")) info->usage = info->size + 1;
    return 0;
}
#endif
#endif

// Keep the real config reader and memory ledger inside the test directory.
FILE *fopen(const char *path, const char *mode) {
    FILE *(*next)(const char *, const char *) = dlsym(RTLD_NEXT, "fopen");
    return next(strcmp(path, "/etc/enpu/vcann-rt/npu_info.config") == 0 ? "npu_info.config" : path, mode);
}

int shm_open(const char *name, int flags, mode_t mode) {
    if (strcmp(name, "/enpu-vmem-test-0") != 0) abort();
    return open("ledger", flags, mode);
}

// Stand in for the driver's libc_sec.so on CPU-only test machines.
int memset_s(void *dst, size_t cap, int value, size_t size) {
    if (size > cap) return -1;
    memset(dst, value, size);
    return 0;
}

int strcpy_s(char *dst, size_t cap, const char *src) {
    if (strlen(src) >= cap) return -1;
    strcpy(dst, src);
    return 0;
}

// Resolved at load time, unused by the probe.
void memcpy_s(void) { abort(); }
void strncpy_s(void) { abort(); }
void snprintf_s(void) { abort(); }
void vsnprintf_s(void) { abort(); }
