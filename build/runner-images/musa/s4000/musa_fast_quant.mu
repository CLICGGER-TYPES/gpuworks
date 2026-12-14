// Native mp_22 MUSA quantization & QSA kernels for MTT S4000:
//   1. W4A16 (GPTQ-Int4 / AWQ): GEMV (M<=2) + 128-bit vectorized Dequant -> muBLAS GEMM
//   2. FP8 E4M3 block-wise (128x128): Dense GEMV (M<=4) + Dequant -> muBLAS GEMM
//   3. FP8 E4M3 block-wise MoE: Zero-CPU-sync MUSA-Graph-safe MoE GEMV (w1 & w2)
//   4. FP8 E4M3 per-tensor/channel Dequant -> muBLAS GEMM
//   5. MXFP8 E4M3 + UE8M0 (32-elem block) Dequant -> muBLAS GEMM
//   6. QSA Fast Radix-Select Top-K (kTopK = 512, 2048) for Qwen4Exp / Qwen4Moe
#include <musa_runtime.h>
#include <musa_fp16.h>
#include <musa_bf16.h>
#include <stdint.h>

template <typename T> __device__ __forceinline__ float to_f32(T v);
template <> __device__ __forceinline__ float to_f32<__half>(__half v) { return __half2float(v); }
template <> __device__ __forceinline__ float to_f32<__mt_bfloat16>(__mt_bfloat16 v) { return __bfloat162float(v); }

template <typename T> __device__ __forceinline__ T from_f32(float v);
template <> __device__ __forceinline__ __half from_f32<__half>(float v) { return __float2half(v); }
template <> __device__ __forceinline__ __mt_bfloat16 from_f32<__mt_bfloat16>(float v) { return __float2bfloat16(v); }

// Branchless FP8 E4M3FN -> float32 decode (zero shared-memory LUT, zero bank conflicts on mp_22 warp=128).
// Exact for all 254 non-NaN E4M3FN values (normals, signed zero, and all 7 subnormal magnitudes).
__device__ __forceinline__ float fp8_e4m3_to_f32_fast(uint32_t bits) {
    uint32_t s = (bits & 0x80u) << 24;
    uint32_t em = bits & 0x7Fu;
    uint32_t norm_bits = s | ((em + (120u << 3)) << 20);
    float v_norm = __uint_as_float(norm_bits);
    float v_sub = __uint_as_float(s | __float_as_uint(float(em) * (1.0f / 512.0f)));
    return (em >= 8u) ? v_norm : v_sub;
}

__device__ __forceinline__ float fp8_e4m3_to_f32(uint8_t bits) {
    return fp8_e4m3_to_f32_fast((uint32_t)bits);
}

// ============================================================================
// 1. W4A16 (GPTQ-Int4 / AWQ) Coalesced Split-K GEMV + Group-Hoisted 2D Dequant
// ============================================================================
template <typename T, int MT>
__global__ void w4a16_gemv_coalesced_kernel(
    const T* __restrict__ x,
    const uint32_t* __restrict__ qweight,
    const T* __restrict__ scales,
    const uint32_t* __restrict__ qzeros,
    float* __restrict__ partial,
    T* __restrict__ y,
    int M, int K, int N, int gs, int has_zp, int zp_bias, int split_k
) {
    int tid = threadIdx.x;
    int nb = blockIdx.x * 128 + tid;
    int m_base = blockIdx.y * MT;
    int sk = blockIdx.z;
    int n_pack = N >> 3;
    int num_groups = K / gs;
    int g_start = (num_groups * sk) / split_k;
    int g_end = (num_groups * (sk + 1)) / split_k;
    if (g_start >= g_end) return;

    float acc[MT][8];
    #pragma unroll
    for (int mi = 0; mi < MT; ++mi) {
        #pragma unroll
        for (int b = 0; b < 8; ++b) acc[mi][b] = 0.f;
    }

    __shared__ float xs[MT][128];

    for (int g = g_start; g < g_end; ++g) {
        int k_base = g * gs;
        float qacc[MT][8];
        float xsum_total[MT];
        #pragma unroll
        for (int mi = 0; mi < MT; ++mi) {
            xsum_total[mi] = 0.f;
            #pragma unroll
            for (int b = 0; b < 8; ++b) qacc[mi][b] = 0.f;
        }
        for (int off = 0; off < gs; off += 128) {
            int chunk = (gs - off < 128) ? (gs - off) : 128;
            #pragma unroll
            for (int mi = 0; mi < MT; ++mi) {
                int m = m_base + mi;
                xs[mi][tid] = (m < M && tid < chunk) ? to_f32(x[(int64_t)m * K + k_base + off + tid]) : 0.f;
            }
            __syncthreads();
            if (nb < n_pack) {
                const uint32_t* qw_col = qweight + (int64_t)(k_base + off) * n_pack + nb;
                int j = 0;
                for (; j + 3 < chunk; j += 4) {
                    uint32_t w0 = qw_col[(int64_t)(j) * n_pack];
                    uint32_t w1 = qw_col[(int64_t)(j + 1) * n_pack];
                    uint32_t w2 = qw_col[(int64_t)(j + 2) * n_pack];
                    uint32_t w3 = qw_col[(int64_t)(j + 3) * n_pack];
                    float xv0[MT], xv1[MT], xv2[MT], xv3[MT];
                    #pragma unroll
                    for (int mi = 0; mi < MT; ++mi) {
                        xv0[mi] = xs[mi][j];
                        xv1[mi] = xs[mi][j + 1];
                        xv2[mi] = xs[mi][j + 2];
                        xv3[mi] = xs[mi][j + 3];
                        xsum_total[mi] += (xv0[mi] + xv1[mi]) + (xv2[mi] + xv3[mi]);
                    }
                    #pragma unroll
                    for (int b = 0; b < 8; ++b) {
                        int sh = b << 2;
                        float q0 = float((w0 >> sh) & 0xFu);
                        float q1 = float((w1 >> sh) & 0xFu);
                        float q2 = float((w2 >> sh) & 0xFu);
                        float q3 = float((w3 >> sh) & 0xFu);
                        #pragma unroll
                        for (int mi = 0; mi < MT; ++mi) {
                            qacc[mi][b] = fmaf(xv0[mi], q0, qacc[mi][b]);
                            qacc[mi][b] = fmaf(xv1[mi], q1, qacc[mi][b]);
                            qacc[mi][b] = fmaf(xv2[mi], q2, qacc[mi][b]);
                            qacc[mi][b] = fmaf(xv3[mi], q3, qacc[mi][b]);
                        }
                    }
                }
                for (; j < chunk; ++j) {
                    uint32_t w = qw_col[(int64_t)j * n_pack];
                    #pragma unroll
                    for (int mi = 0; mi < MT; ++mi) xsum_total[mi] += xs[mi][j];
                    #pragma unroll
                    for (int b = 0; b < 8; ++b) {
                        float q = float((w >> (b << 2)) & 0xFu);
                        #pragma unroll
                        for (int mi = 0; mi < MT; ++mi) {
                            qacc[mi][b] = fmaf(xs[mi][j], q, qacc[mi][b]);
                        }
                    }
                }
            }
            __syncthreads();
        }
        if (nb < n_pack) {
            uint32_t qz = has_zp ? qzeros[(int64_t)g * n_pack + nb] : 0u;
            uint4 sc_raw = reinterpret_cast<const uint4*>(scales + (int64_t)g * N + (nb << 3))[0];
            const T* sc = reinterpret_cast<const T*>(&sc_raw);
            #pragma unroll
            for (int b = 0; b < 8; ++b) {
                float s_f = to_f32(sc[b]);
                float z = float(has_zp ? ((qz >> (b << 2)) & 0xFu) : (uint32_t)zp_bias);
                #pragma unroll
                for (int mi = 0; mi < MT; ++mi) {
                    acc[mi][b] = fmaf(s_f, qacc[mi][b] - z * xsum_total[mi], acc[mi][b]);
                }
            }
        }
    }

    if (nb < n_pack) {
        #pragma unroll
        for (int mi = 0; mi < MT; ++mi) {
            int m = m_base + mi;
            if (m >= M) continue;
            if (split_k == 1) {
                T out8[8];
                #pragma unroll
                for (int b = 0; b < 8; ++b) out8[b] = from_f32<T>(acc[mi][b]);
                reinterpret_cast<uint4*>(y + (int64_t)m * N + (nb << 3))[0] = reinterpret_cast<const uint4*>(out8)[0];
            } else {
                float* dst = partial + ((int64_t)sk * M + m) * N + (nb << 3);
                #pragma unroll
                for (int b = 0; b < 8; ++b) dst[b] = acc[mi][b];
            }
        }
    }
}

template <typename T>
__global__ void w4a16_reduce_splitk_kernel(
    const float* __restrict__ partial,
    T* __restrict__ y,
    int total_elems, int split_k
) {
    int idx = blockIdx.x * blockDim.x + threadIdx.x;
    if (idx >= total_elems) return;
    float s = 0.f;
    for (int sk = 0; sk < split_k; ++sk) {
        s += partial[(int64_t)sk * total_elems + idx];
    }
    y[idx] = from_f32<T>(s);
}

// Group-hoisted 2D W4A16 dequant: loads scales (16B uint4) and qzeros ONCE per ROWS_PER_TH rows,
// zero 64-bit divisions, coalesced uint4 writes (measured 622.8 GB/s = 92.2% of copy roof on mp_22).
template <typename T, int ROWS_PER_TH>
__global__ void w4a16_dequant_2d_kernel(
    const uint32_t* __restrict__ qweight,
    const T* __restrict__ scales,
    const uint32_t* __restrict__ qzeros,
    T* __restrict__ out,
    int K, int N, int gs, int has_zp, int zp_bias
) {
    int n_pack = N >> 3;
    int nb = blockIdx.x * blockDim.x + threadIdx.x;
    if (nb >= n_pack) return;
    int k_start = blockIdx.y * ROWS_PER_TH;
    if (k_start >= K) return;
    int g = k_start / gs;
    uint4 sc_raw = reinterpret_cast<const uint4*>(scales + (int64_t)g * N + (nb << 3))[0];
    const T* sc_t = reinterpret_cast<const T*>(&sc_raw);
    uint32_t qz = has_zp ? qzeros[(int64_t)g * n_pack + nb] : 0u;
    float sf[8], zsf[8];
    #pragma unroll
    for (int j = 0; j < 8; ++j) {
        sf[j] = to_f32(sc_t[j]);
        float z = float(has_zp ? ((qz >> (j << 2)) & 0xFu) : (uint32_t)zp_bias);
        zsf[j] = -z * sf[j];
    }
    int k_end = (k_start + ROWS_PER_TH < K) ? (k_start + ROWS_PER_TH) : K;
    for (int k = k_start; k < k_end; ++k) {
        uint32_t qw = qweight[(int64_t)k * n_pack + nb];
        T vals[8];
        #pragma unroll
        for (int j = 0; j < 8; ++j) {
            float q = float((qw >> (j << 2)) & 0xFu);
            vals[j] = from_f32<T>(fmaf(q, sf[j], zsf[j]));
        }
        reinterpret_cast<uint4*>(out + (int64_t)k * N + (nb << 3))[0] = reinterpret_cast<const uint4*>(vals)[0];
    }
}

// ============================================================================
// 2. FP8 E4M3 Block-Wise (bn x bk, e.g. 128x128) Branchless GEMV + 2D Dequant
// ============================================================================
template <typename T, int MT>
__global__ void fp8_block_gemv_vec_kernel(
    const T* __restrict__ x,          // [M, K]
    const uint8_t* __restrict__ w_fp8,// [N, K], K % 16 == 0, bk % 16 == 0
    const float* __restrict__ scales, // [sn, sk]
    T* __restrict__ y,                // [M, N]
    int M, int N, int K, int bn, int bk, int sk_stride
) {
    int tid = threadIdx.x;
    int n_base = blockIdx.x << 2;
    int m_base = blockIdx.y * MT;
    float acc[MT][4];
    #pragma unroll
    for (int mi = 0; mi < MT; ++mi) {
        #pragma unroll
        for (int r = 0; r < 4; ++r) acc[mi][r] = 0.0f;
    }

    int k16_total = K >> 4;
    int bk_shift = (bk == 128) ? 7 : 0;

    const uint4* wp[4];
    const float* sp[4];
    int valid[4];
    #pragma unroll
    for (int r = 0; r < 4; ++r) {
        int n = n_base + r;
        valid[r] = (n < N);
        wp[r] = valid[r] ? reinterpret_cast<const uint4*>(w_fp8 + (int64_t)n * K) : nullptr;
        sp[r] = valid[r] ? (scales + ((bn == 128) ? (n >> 7) : (n / bn)) * sk_stride) : nullptr;
    }

    for (int k16 = tid; k16 < k16_total; k16 += 128) {
        int k = k16 << 4;
        int kb = bk_shift ? (k >> 7) : (k / bk);

        uint4 wv[4];
        float scv[4];
        #pragma unroll
        for (int r = 0; r < 4; ++r) {
            if (valid[r]) {
                wv[r] = wp[r][k16];
                scv[r] = sp[r][kb];
            } else {
                wv[r] = make_uint4(0u, 0u, 0u, 0u);
                scv[r] = 0.0f;
            }
        }

        // Load 16 inputs per token using 2x uint4 (32B coalesced) and decode FP8 branchlessly
        float xv[MT][16];
        #pragma unroll
        for (int mi = 0; mi < MT; ++mi) {
            int m = m_base + mi;
            if (m < M) {
                const uint4* xp = reinterpret_cast<const uint4*>(x + (int64_t)m * K + k);
                uint4 x0 = xp[0], x1 = xp[1];
                const T* t0 = reinterpret_cast<const T*>(&x0);
                const T* t1 = reinterpret_cast<const T*>(&x1);
                #pragma unroll
                for (int i = 0; i < 8; ++i) xv[mi][i] = to_f32(t0[i]);
                #pragma unroll
                for (int i = 0; i < 8; ++i) xv[mi][i + 8] = to_f32(t1[i]);
            } else {
                #pragma unroll
                for (int i = 0; i < 16; ++i) xv[mi][i] = 0.0f;
            }
        }

        #pragma unroll
        for (int r = 0; r < 4; ++r) {
            if (valid[r]) {
                uint32_t words[4] = {wv[r].x, wv[r].y, wv[r].z, wv[r].w};
                float sc = scv[r];
                float dot[MT];
                #pragma unroll
                for (int mi = 0; mi < MT; ++mi) dot[mi] = 0.0f;
                #pragma unroll
                for (int c = 0; c < 4; ++c) {
                    uint32_t w4 = words[c];
                    float f0 = fp8_e4m3_to_f32_fast(w4 & 0xFFu);
                    float f1 = fp8_e4m3_to_f32_fast((w4 >> 8) & 0xFFu);
                    float f2 = fp8_e4m3_to_f32_fast((w4 >> 16) & 0xFFu);
                    float f3 = fp8_e4m3_to_f32_fast((w4 >> 24) & 0xFFu);
                    #pragma unroll
                    for (int mi = 0; mi < MT; ++mi) {
                        dot[mi] = fmaf(xv[mi][c * 4 + 0], f0, dot[mi]);
                        dot[mi] = fmaf(xv[mi][c * 4 + 1], f1, dot[mi]);
                        dot[mi] = fmaf(xv[mi][c * 4 + 2], f2, dot[mi]);
                        dot[mi] = fmaf(xv[mi][c * 4 + 3], f3, dot[mi]);
                    }
                }
                #pragma unroll
                for (int mi = 0; mi < MT; ++mi) acc[mi][r] = fmaf(dot[mi], sc, acc[mi][r]);
            }
        }
    }

    __shared__ float smem[128][4];
    #pragma unroll
    for (int mi = 0; mi < MT; ++mi) {
        int m = m_base + mi;
        if (m >= M) continue;
        #pragma unroll
        for (int r = 0; r < 4; ++r) smem[tid][r] = acc[mi][r];
        __syncthreads();
        for (int s = 64; s > 0; s >>= 1) {
            if (tid < s) {
                #pragma unroll
                for (int r = 0; r < 4; ++r) smem[tid][r] += smem[tid + s][r];
            }
            __syncthreads();
        }
        if (tid < 4 && valid[tid]) {
            y[(int64_t)m * N + n_base + tid] = from_f32<T>(smem[0][tid]);
        }
        __syncthreads();
    }
}

template <typename T>
__global__ void fp8_block_gemv_kernel(
    const T* __restrict__ x,          // [M, K]
    const uint8_t* __restrict__ w_fp8,// [N, K]
    const float* __restrict__ scales, // [sn, sk]
    T* __restrict__ y,                // [M, N]
    int M, int N, int K, int bn, int bk, int sk_stride
) {
    int tid = threadIdx.x;
    int n_base = blockIdx.x << 2;
    int m = blockIdx.y;
    float acc[4] = {0.0f, 0.0f, 0.0f, 0.0f};
    const T* xm = x + (int64_t)m * K;
    int k4_total = K >> 2;
    int bk_shift = (bk == 128) ? 7 : 0;

    const uint32_t* wp[4];
    const float* sp[4];
    int valid[4];
    #pragma unroll
    for (int r = 0; r < 4; ++r) {
        int n = n_base + r;
        valid[r] = (n < N);
        wp[r] = valid[r] ? reinterpret_cast<const uint32_t*>(w_fp8 + (int64_t)n * K) : nullptr;
        sp[r] = valid[r] ? (scales + (n / bn) * sk_stride) : nullptr;
    }

    for (int k4 = tid; k4 < k4_total; k4 += 128) {
        int k = k4 << 2;
        uint2 x_raw = reinterpret_cast<const uint2*>(xm)[k4];
        const T* xp = reinterpret_cast<const T*>(&x_raw);
        float xv0 = to_f32(xp[0]);
        float xv1 = to_f32(xp[1]);
        float xv2 = to_f32(xp[2]);
        float xv3 = to_f32(xp[3]);
        int kb = bk_shift ? (k >> 7) : (k / bk);

        #pragma unroll
        for (int r = 0; r < 4; ++r) {
            if (valid[r]) {
                float sc = sp[r][kb];
                uint32_t w4 = wp[r][k4];
                float dot = xv0 * fp8_e4m3_to_f32_fast(w4 & 0xFFu)
                          + xv1 * fp8_e4m3_to_f32_fast((w4 >> 8) & 0xFFu)
                          + xv2 * fp8_e4m3_to_f32_fast((w4 >> 16) & 0xFFu)
                          + xv3 * fp8_e4m3_to_f32_fast((w4 >> 24) & 0xFFu);
                acc[r] = fmaf(dot, sc, acc[r]);
            }
        }
    }

    __shared__ float smem[128][4];
    #pragma unroll
    for (int r = 0; r < 4; ++r) smem[tid][r] = acc[r];
    __syncthreads();
    for (int s = 64; s > 0; s >>= 1) {
        if (tid < s) {
            #pragma unroll
            for (int r = 0; r < 4; ++r) smem[tid][r] += smem[tid + s][r];
        }
        __syncthreads();
    }
    if (tid < 4 && valid[tid]) {
        y[(int64_t)m * N + n_base + tid] = from_f32<T>(smem[0][tid]);
    }
}

// Fast 2D branchless FP8 block dequant: uint4 (16B) load -> 2x uint4 (32B) store,
// zero shared-memory LUT, zero 64-bit divisions (measured 670.0 GB/s = 99.2% of copy roof on mp_22).
template <typename T>
__global__ void fp8_block_dequant_vec16_kernel(
    const uint8_t* __restrict__ w_fp8,
    const float* __restrict__ scales,
    T* __restrict__ out,
    int N, int K, int bn, int bk, int sk_stride
) {
    int k16 = blockIdx.x * blockDim.x + threadIdx.x;
    int k16_total = K >> 4;
    int n = blockIdx.y;
    if (k16 >= k16_total || n >= N) return;
    int k = k16 << 4;
    int nb = (bn == 128) ? (n >> 7) : (n / bn);
    int kb = (bk == 128) ? (k >> 7) : (k / bk);
    float sc = scales[nb * sk_stride + kb];
    int64_t off = (int64_t)n * K + k;
    uint4 raw = reinterpret_cast<const uint4*>(w_fp8 + off)[0];
    uint32_t words[4] = {raw.x, raw.y, raw.z, raw.w};
    T vals[16];
    #pragma unroll
    for (int i = 0; i < 4; ++i) {
        uint32_t w = words[i];
        vals[i * 4 + 0] = from_f32<T>(fp8_e4m3_to_f32_fast(w & 0xFFu) * sc);
        vals[i * 4 + 1] = from_f32<T>(fp8_e4m3_to_f32_fast((w >> 8) & 0xFFu) * sc);
        vals[i * 4 + 2] = from_f32<T>(fp8_e4m3_to_f32_fast((w >> 16) & 0xFFu) * sc);
        vals[i * 4 + 3] = from_f32<T>(fp8_e4m3_to_f32_fast((w >> 24) & 0xFFu) * sc);
    }
    uint4* dst = reinterpret_cast<uint4*>(out + off);
    const uint4* src_v = reinterpret_cast<const uint4*>(vals);
    dst[0] = src_v[0];
    dst[1] = src_v[1];
}

template <typename T>
__global__ void fp8_block_dequant_kernel(
    const uint8_t* __restrict__ w_fp8,
    const float* __restrict__ scales,
    T* __restrict__ out,
    int N, int K, int bn, int bk, int sk_stride
) {
    int k4 = blockIdx.x * blockDim.x + threadIdx.x;
    int k4_total = K >> 2;
    int n = blockIdx.y;
    if (k4 >= k4_total || n >= N) return;
    int k = k4 << 2;
    int nb = (bn == 128) ? (n >> 7) : (n / bn);
    int kb = (bk == 128) ? (k >> 7) : (k / bk);
    float sc = scales[nb * sk_stride + kb];
    int64_t off = (int64_t)n * K + k;
    uint32_t packed = reinterpret_cast<const uint32_t*>(w_fp8 + off)[0];
    T vals[4];
    #pragma unroll
    for (int j = 0; j < 4; ++j) {
        vals[j] = from_f32<T>(fp8_e4m3_to_f32_fast((packed >> (j * 8)) & 0xFFu) * sc);
    }
    reinterpret_cast<uint2*>(out + off)[0] = reinterpret_cast<const uint2*>(vals)[0];
}

// ============================================================================
// 3. FP8 E4M3 Block-Wise MoE GEMV (Zero Host Sync, MUSA-Graph Safe, Branchless!)
// ============================================================================
// Sub-warp vectorized 16B (uint4) MoE GEMV: 1 row per SUBWARP threads (NS = 128/SUBWARP rows/block),
// 1/4 register pressure, 100% lane utilization for small/medium K (640/1024/2048/2560), log2(SUBWARP) barriers.
template <typename T, int SUBWARP>
__global__ void fp8_moe_gemv_subwarp_kernel(
    const T* __restrict__ x,
    const uint8_t* __restrict__ w_fp8,      // [E, N, K]
    const float* __restrict__ scales,       // [E, sn, sk] or [E, N] or [E]
    const int32_t* __restrict__ topk_ids,   // [M * topk]
    const int32_t* __restrict__ expert_map, // [global_E] or nullptr
    const float* __restrict__ topk_weights, // [M * topk] or nullptr
    T* __restrict__ out,                    // [M * topk, N]
    int E, int M, int topk, int N, int K,
    int bn, int bk, int sn_stride, int sk_stride,
    int x_mode, int scale_mode
) {
    constexpr int NS = 128 / SUBWARP;
    int tid = threadIdx.x;
    int sw = tid / SUBWARP;
    int lane = tid & (SUBWARP - 1);
    int n = blockIdx.x * NS + sw;
    int slot = blockIdx.y;
    int eid = topk_ids[slot];
    if (expert_map != nullptr) {
        eid = (eid >= 0) ? expert_map[eid] : -1;
    }
    if (eid < 0 || eid >= E) {
        if (lane == 0 && n < N) {
            out[(int64_t)slot * N + n] = from_f32<T>(0.0f);
        }
        return;
    }

    bool valid = (n < N);
    float acc = 0.0f;
    if (valid) {
        int m = (x_mode == 0) ? (slot / topk) : slot;
        const T* xm = x + (int64_t)m * K;
        const uint8_t* we = w_fp8 + (int64_t)eid * N * K;
        const float* se = (scale_mode == 0) ? (scales + (int64_t)eid * sn_stride * sk_stride)
                        : (scale_mode == 1) ? (scales + (int64_t)eid * N)
                                            : (scales + eid);
        const uint4* wp = reinterpret_cast<const uint4*>(we + (int64_t)n * K);
        const float* sp = (scale_mode == 0) ? (se + ((bn == 128) ? (n >> 7) : (n / bn)) * sk_stride)
                        : (scale_mode == 1) ? (se + n)
                                            : se;
        int bk_shift = (bk == 128) ? 7 : 0;
        int k16_total = K >> 4;
        for (int k16 = lane; k16 < k16_total; k16 += SUBWARP) {
            int k = k16 << 4;
            const uint4* xp = reinterpret_cast<const uint4*>(xm + k);
            uint4 x0 = xp[0], x1 = xp[1];
            const T* t0 = reinterpret_cast<const T*>(&x0);
            const T* t1 = reinterpret_cast<const T*>(&x1);
            uint4 wv = wp[k16];
            float sc = (scale_mode == 0) ? sp[bk_shift ? (k >> 7) : (k / bk)] : sp[0];
            uint32_t words[4] = {wv.x, wv.y, wv.z, wv.w};
            float dot = 0.0f;
            #pragma unroll
            for (int i = 0; i < 2; ++i) {
                uint32_t w4 = words[i];
                dot = fmaf(to_f32(t0[i * 4 + 0]), fp8_e4m3_to_f32_fast(w4 & 0xFFu), dot);
                dot = fmaf(to_f32(t0[i * 4 + 1]), fp8_e4m3_to_f32_fast((w4 >> 8) & 0xFFu), dot);
                dot = fmaf(to_f32(t0[i * 4 + 2]), fp8_e4m3_to_f32_fast((w4 >> 16) & 0xFFu), dot);
                dot = fmaf(to_f32(t0[i * 4 + 3]), fp8_e4m3_to_f32_fast((w4 >> 24) & 0xFFu), dot);
            }
            #pragma unroll
            for (int i = 0; i < 2; ++i) {
                uint32_t w4 = words[i + 2];
                dot = fmaf(to_f32(t1[i * 4 + 0]), fp8_e4m3_to_f32_fast(w4 & 0xFFu), dot);
                dot = fmaf(to_f32(t1[i * 4 + 1]), fp8_e4m3_to_f32_fast((w4 >> 8) & 0xFFu), dot);
                dot = fmaf(to_f32(t1[i * 4 + 2]), fp8_e4m3_to_f32_fast((w4 >> 16) & 0xFFu), dot);
                dot = fmaf(to_f32(t1[i * 4 + 3]), fp8_e4m3_to_f32_fast((w4 >> 24) & 0xFFu), dot);
            }
            acc = fmaf(dot, sc, acc);
        }
    }

    __shared__ float smem[128];
    smem[tid] = acc;
    __syncthreads();
    #pragma unroll
    for (int s = SUBWARP >> 1; s > 0; s >>= 1) {
        if (lane < s) {
            smem[tid] += smem[tid + s];
        }
        __syncthreads();
    }
    if (lane == 0 && valid) {
        float val = smem[tid];
        if (topk_weights != nullptr) {
            val *= topk_weights[slot];
        }
        out[(int64_t)slot * N + n] = from_f32<T>(val);
    }
}

// Vectorized 16B (uint4) fast path when K % 16 == 0 and (scale_mode != 0 or bk % 16 == 0).
template <typename T>
__global__ void fp8_moe_gemv_vec16_kernel(
    const T* __restrict__ x,
    const uint8_t* __restrict__ w_fp8,      // [E, N, K]
    const float* __restrict__ scales,       // [E, sn, sk] or [E, N] or [E]
    const int32_t* __restrict__ topk_ids,   // [M * topk]
    const int32_t* __restrict__ expert_map, // [global_E] or nullptr
    const float* __restrict__ topk_weights, // [M * topk] or nullptr
    T* __restrict__ out,                    // [M * topk, N]
    int E, int M, int topk, int N, int K,
    int bn, int bk, int sn_stride, int sk_stride,
    int x_mode, int scale_mode
) {
    int tid = threadIdx.x;
    int n_base = blockIdx.x << 2;
    int slot = blockIdx.y;
    int eid = topk_ids[slot];
    if (expert_map != nullptr) {
        eid = (eid >= 0) ? expert_map[eid] : -1;
    }
    if (eid < 0 || eid >= E) {
        if (tid < 4 && (n_base + tid) < N) {
            out[(int64_t)slot * N + n_base + tid] = from_f32<T>(0.0f);
        }
        return;
    }

    int m = (x_mode == 0) ? (slot / topk) : slot;
    const T* xm = x + (int64_t)m * K;
    const uint8_t* we = w_fp8 + (int64_t)eid * N * K;
    const float* se = (scale_mode == 0) ? (scales + (int64_t)eid * sn_stride * sk_stride)
                    : (scale_mode == 1) ? (scales + (int64_t)eid * N)
                                        : (scales + eid);

    int bk_shift = (bk == 128) ? 7 : 0;
    const uint4* wp[4];
    const float* sp[4];
    int valid[4];
    #pragma unroll
    for (int r = 0; r < 4; ++r) {
        int n = n_base + r;
        valid[r] = (n < N);
        wp[r] = valid[r] ? reinterpret_cast<const uint4*>(we + (int64_t)n * K) : nullptr;
        sp[r] = !valid[r] ? nullptr
              : (scale_mode == 0) ? (se + ((bn == 128) ? (n >> 7) : (n / bn)) * sk_stride)
              : (scale_mode == 1) ? (se + n)
                                  : se;
    }

    float acc[4] = {0.0f, 0.0f, 0.0f, 0.0f};
    int k16_total = K >> 4;
    for (int k16 = tid; k16 < k16_total; k16 += 128) {
        int k = k16 << 4;
        const uint4* xp = reinterpret_cast<const uint4*>(xm + k);
        uint4 x0 = xp[0], x1 = xp[1];
        const T* t0 = reinterpret_cast<const T*>(&x0);
        const T* t1 = reinterpret_cast<const T*>(&x1);
        float xf[16];
        #pragma unroll
        for (int i = 0; i < 8; ++i) xf[i] = to_f32(t0[i]);
        #pragma unroll
        for (int i = 0; i < 8; ++i) xf[i + 8] = to_f32(t1[i]);
        int kb = (scale_mode == 0) ? (bk_shift ? (k >> 7) : (k / bk)) : 0;

        #pragma unroll
        for (int r = 0; r < 4; ++r) {
            if (valid[r]) {
                float sc = (scale_mode == 0) ? sp[r][kb] : sp[r][0];
                uint4 wv = wp[r][k16];
                uint32_t words[4] = {wv.x, wv.y, wv.z, wv.w};
                float dot = 0.0f;
                #pragma unroll
                for (int c = 0; c < 4; ++c) {
                    uint32_t w4 = words[c];
                    dot = fmaf(xf[c * 4 + 0], fp8_e4m3_to_f32_fast(w4 & 0xFFu), dot);
                    dot = fmaf(xf[c * 4 + 1], fp8_e4m3_to_f32_fast((w4 >> 8) & 0xFFu), dot);
                    dot = fmaf(xf[c * 4 + 2], fp8_e4m3_to_f32_fast((w4 >> 16) & 0xFFu), dot);
                    dot = fmaf(xf[c * 4 + 3], fp8_e4m3_to_f32_fast((w4 >> 24) & 0xFFu), dot);
                }
                acc[r] = fmaf(dot, sc, acc[r]);
            }
        }
    }

    __shared__ float smem[128][4];
    #pragma unroll
    for (int r = 0; r < 4; ++r) smem[tid][r] = acc[r];
    __syncthreads();
    for (int s = 64; s > 0; s >>= 1) {
        if (tid < s) {
            #pragma unroll
            for (int r = 0; r < 4; ++r) smem[tid][r] += smem[tid + s][r];
        }
        __syncthreads();
    }
    if (tid < 4 && valid[tid]) {
        float val = smem[0][tid];
        if (topk_weights != nullptr) {
            val *= topk_weights[slot];
        }
        out[(int64_t)slot * N + n_base + tid] = from_f32<T>(val);
    }
}

template <typename T>
__global__ void fp8_moe_gemv_kernel(
    const T* __restrict__ x,
    const uint8_t* __restrict__ w_fp8,      // [E, N, K]
    const float* __restrict__ scales,       // [E, sn, sk] or [E, N] or [E]
    const int32_t* __restrict__ topk_ids,   // [M * topk]
    const int32_t* __restrict__ expert_map, // [global_E] or nullptr
    const float* __restrict__ topk_weights, // [M * topk] or nullptr
    T* __restrict__ out,                    // [M * topk, N]
    int E, int M, int topk, int N, int K,
    int bn, int bk, int sn_stride, int sk_stride,
    int x_mode, int scale_mode
) {
    int tid = threadIdx.x;
    int n_base = blockIdx.x << 2;
    int slot = blockIdx.y;
    int eid = topk_ids[slot];
    if (expert_map != nullptr) {
        eid = (eid >= 0) ? expert_map[eid] : -1;
    }
    if (eid < 0 || eid >= E) {
        if (tid < 4 && (n_base + tid) < N) {
            out[(int64_t)slot * N + n_base + tid] = from_f32<T>(0.0f);
        }
        return;
    }

    int m = (x_mode == 0) ? (slot / topk) : slot;
    const T* xm = x + (int64_t)m * K;
    const uint8_t* we = w_fp8 + (int64_t)eid * N * K;
    const float* se = (scale_mode == 0) ? (scales + (int64_t)eid * sn_stride * sk_stride)
                    : (scale_mode == 1) ? (scales + (int64_t)eid * N)
                                        : (scales + eid);

    int bk_shift = (bk == 128) ? 7 : 0;
    const uint32_t* wp[4];
    const float* sp[4];
    int valid[4];
    #pragma unroll
    for (int r = 0; r < 4; ++r) {
        int n = n_base + r;
        valid[r] = (n < N);
        wp[r] = valid[r] ? reinterpret_cast<const uint32_t*>(we + (int64_t)n * K) : nullptr;
        sp[r] = !valid[r] ? nullptr
              : (scale_mode == 0) ? (se + (n / bn) * sk_stride)
              : (scale_mode == 1) ? (se + n)
                                  : se;
    }

    float acc[4] = {0.0f, 0.0f, 0.0f, 0.0f};
    int k4_total = K >> 2;
    for (int k4 = tid; k4 < k4_total; k4 += 128) {
        int k = k4 << 2;
        uint2 x_raw = reinterpret_cast<const uint2*>(xm)[k4];
        const T* xp = reinterpret_cast<const T*>(&x_raw);
        float xv0 = to_f32(xp[0]);
        float xv1 = to_f32(xp[1]);
        float xv2 = to_f32(xp[2]);
        float xv3 = to_f32(xp[3]);
        int kb = (scale_mode == 0) ? (bk_shift ? (k >> 7) : (k / bk)) : 0;

        #pragma unroll
        for (int r = 0; r < 4; ++r) {
            if (valid[r]) {
                float sc = (scale_mode == 0) ? sp[r][kb] : sp[r][0];
                uint32_t w4 = wp[r][k4];
                float dot = xv0 * fp8_e4m3_to_f32_fast(w4 & 0xFFu)
                          + xv1 * fp8_e4m3_to_f32_fast((w4 >> 8) & 0xFFu)
                          + xv2 * fp8_e4m3_to_f32_fast((w4 >> 16) & 0xFFu)
                          + xv3 * fp8_e4m3_to_f32_fast((w4 >> 24) & 0xFFu);
                acc[r] = fmaf(dot, sc, acc[r]);
            }
        }
    }

    __shared__ float smem[128][4];
    #pragma unroll
    for (int r = 0; r < 4; ++r) smem[tid][r] = acc[r];
    __syncthreads();
    for (int s = 64; s > 0; s >>= 1) {
        if (tid < s) {
            #pragma unroll
            for (int r = 0; r < 4; ++r) smem[tid][r] += smem[tid + s][r];
        }
        __syncthreads();
    }
    if (tid < 4 && valid[tid]) {
        float val = smem[0][tid];
        if (topk_weights != nullptr) {
            val *= topk_weights[slot];
        }
        out[(int64_t)slot * N + n_base + tid] = from_f32<T>(val);
    }
}

// ============================================================================
// 4. FP8 E4M3 Per-Tensor / Per-Channel 2D Vectorized Dequant
// ============================================================================
template <typename T>
__global__ void fp8_scale_dequant_vec16_kernel(
    const uint8_t* __restrict__ w_fp8, // [N, K]
    const float* __restrict__ scales,  // [1] if per_channel==0 else [N]
    T* __restrict__ out,               // [N, K]
    int N, int K, int per_channel
) {
    int k16 = blockIdx.x * blockDim.x + threadIdx.x;
    int k16_total = K >> 4;
    int n = blockIdx.y;
    if (k16 >= k16_total || n >= N) return;
    float sc = per_channel ? scales[n] : scales[0];
    int64_t off = (int64_t)n * K + (k16 << 4);
    uint4 raw = reinterpret_cast<const uint4*>(w_fp8 + off)[0];
    uint32_t words[4] = {raw.x, raw.y, raw.z, raw.w};
    T vals[16];
    #pragma unroll
    for (int i = 0; i < 4; ++i) {
        uint32_t w = words[i];
        vals[i * 4 + 0] = from_f32<T>(fp8_e4m3_to_f32_fast(w & 0xFFu) * sc);
        vals[i * 4 + 1] = from_f32<T>(fp8_e4m3_to_f32_fast((w >> 8) & 0xFFu) * sc);
        vals[i * 4 + 2] = from_f32<T>(fp8_e4m3_to_f32_fast((w >> 16) & 0xFFu) * sc);
        vals[i * 4 + 3] = from_f32<T>(fp8_e4m3_to_f32_fast((w >> 24) & 0xFFu) * sc);
    }
    uint4* dst = reinterpret_cast<uint4*>(out + off);
    const uint4* src_v = reinterpret_cast<const uint4*>(vals);
    dst[0] = src_v[0];
    dst[1] = src_v[1];
}

template <typename T>
__global__ void fp8_scale_dequant_kernel(
    const uint8_t* __restrict__ w_fp8, // [N, K]
    const float* __restrict__ scales,  // [1] if per_channel==0 else [N]
    T* __restrict__ out,               // [N, K]
    int N, int K, int per_channel
) {
    int k4 = blockIdx.x * blockDim.x + threadIdx.x;
    int k4_total = K >> 2;
    int n = blockIdx.y;
    if (k4 >= k4_total || n >= N) return;
    float sc = per_channel ? scales[n] : scales[0];
    int64_t off = (int64_t)n * K + (k4 << 2);
    uint32_t packed = reinterpret_cast<const uint32_t*>(w_fp8 + off)[0];
    T vals[4];
    #pragma unroll
    for (int j = 0; j < 4; ++j) {
        vals[j] = from_f32<T>(fp8_e4m3_to_f32_fast((packed >> (j * 8)) & 0xFFu) * sc);
    }
    reinterpret_cast<uint2*>(out + off)[0] = reinterpret_cast<const uint2*>(vals)[0];
}

// ============================================================================
// 5. MXFP8 E4M3 + UE8M0 (32-elem block along K) Dequant
// ============================================================================
template <typename T>
__global__ void mxfp8_dequant_kernel(
    const uint8_t* __restrict__ w_fp8,
    const uint8_t* __restrict__ ue8m0_scales,
    T* __restrict__ out,
    int N, int K
) {
    int64_t idx4 = (int64_t)blockIdx.x * blockDim.x + threadIdx.x;
    int64_t total4 = ((int64_t)N * K) >> 2;
    if (idx4 >= total4) return;
    int64_t elem = idx4 << 2;
    int n = (int)(elem / K);
    int k = (int)(elem - (int64_t)n * K);
    uint8_t e8m0 = ue8m0_scales[(int64_t)n * (K >> 5) + (k >> 5)];
    float sc = (e8m0 == 255) ? 0.0f : __uint_as_float(uint32_t(e8m0) << 23);
    uint32_t packed = reinterpret_cast<const uint32_t*>(w_fp8)[idx4];
    T vals[4];
    #pragma unroll
    for (int j = 0; j < 4; ++j) {
        uint8_t b = (packed >> (j * 8)) & 0xFFu;
        vals[j] = from_f32<T>(fp8_e4m3_to_f32(b) * sc);
    }
    reinterpret_cast<uint2*>(out + elem)[0] = reinterpret_cast<const uint2*>(vals)[0];
}

// ============================================================================
// 6. QSA Radix-Select Fast Top-K (adapted from MooreThreads/vllm-musa for mp_22)
// ============================================================================
namespace fast_topk_detail {
constexpr uint32_t kThreadsPerBlock = 1024;
constexpr size_t kSmemBytes = 8 * 1024 * sizeof(uint32_t);

struct FastTopKParams {
    const float* __restrict__ input;
    const int32_t* __restrict__ row_starts;
    int32_t* __restrict__ indices;
    const int32_t* __restrict__ lengths;
    int64_t input_stride;
};

__device__ __forceinline__ uint8_t convert_to_uint8(float x) {
    const __half h = __float2half_rn(x);
    const uint16_t bits = __half_as_ushort(h);
    const uint16_t key = (bits & 0x8000) ? static_cast<uint16_t>(~bits)
                                         : static_cast<uint16_t>(bits | 0x8000);
    return static_cast<uint8_t>(key >> 8);
}

__device__ __forceinline__ uint32_t convert_to_uint32(float x) {
    const uint32_t bits = __float_as_uint(x);
    return (bits & 0x80000000u) ? ~bits : (bits | 0x80000000u);
}

template <int kTopK>
__device__ __forceinline__ void naive_topk(
    const float* __restrict__ score, int32_t* __restrict__ indice, int32_t length) {
    const int tid = threadIdx.x;
    for (int i = tid; i < kTopK; i += kThreadsPerBlock) {
        indice[i] = (i < length) ? i : -1;
    }
}

template <int kTopK>
__device__ __forceinline__ void radix_select_topk(
    const float* __restrict__ input, int* __restrict__ index, int row_start, int length) {
    int topk = kTopK;
    constexpr int BLOCK_SIZE = kThreadsPerBlock;
    constexpr int RADIX = 256;
    constexpr int SMEM_INPUT_SIZE = kSmemBytes / (2 * sizeof(int));

    alignas(128) __shared__ int s_histogram_buf[2][RADIX + 128];
    alignas(128) __shared__ int s_counter;
    alignas(128) __shared__ int s_threshold_bin_id;
    alignas(128) __shared__ int s_num_input[2];

    auto& s_histogram = s_histogram_buf[0];
    extern __shared__ int s_input_idx[][SMEM_INPUT_SIZE];
    const int tx = threadIdx.x;

    if (tx < RADIX + 1) s_histogram[tx] = 0;
    __syncthreads();

    for (int idx = tx; idx < length; idx += BLOCK_SIZE) {
        const auto bin = convert_to_uint8(input[idx + row_start]);
        ::atomicAdd(&s_histogram[bin], 1);
    }
    __syncthreads();

    const auto run_cumsum = [&] {
#pragma unroll 8
        for (int i = 0; i < 8; ++i) {
            if (tx < RADIX) {
                const int j = 1 << i;
                const int k = i & 1;
                int value = s_histogram_buf[k][tx];
                if (tx < RADIX - j) value += s_histogram_buf[k][tx + j];
                s_histogram_buf[k ^ 1][tx] = value;
            }
            __syncthreads();
        }
    };

    run_cumsum();
    if (tx < RADIX && s_histogram[tx] > topk && s_histogram[tx + 1] <= topk) {
        s_threshold_bin_id = tx;
        s_num_input[0] = 0;
        s_counter = 0;
    }
    __syncthreads();

    const int threshold_bin = s_threshold_bin_id;
    topk -= s_histogram[threshold_bin + 1];

    if (topk == 0) {
        for (int idx = tx; idx < length; idx += BLOCK_SIZE) {
            const int bin = static_cast<int>(convert_to_uint8(input[idx + row_start]));
            if (bin > threshold_bin) {
                const int pos = ::atomicAdd(&s_counter, 1);
                index[pos] = idx;
            }
        }
        __syncthreads();
        return;
    } else {
        __syncthreads();
        if (tx < RADIX + 1) s_histogram[tx] = 0;
        __syncthreads();
        for (int idx = tx; idx < length; idx += BLOCK_SIZE) {
            const float raw_input = input[idx + row_start];
            const int bin = static_cast<int>(convert_to_uint8(raw_input));
            if (bin > threshold_bin) {
                const int pos = ::atomicAdd(&s_counter, 1);
                index[pos] = idx;
            } else if (bin == threshold_bin) {
                const int pos = ::atomicAdd(&s_num_input[0], 1);
                if (pos < SMEM_INPUT_SIZE) {
                    s_input_idx[0][pos] = idx;
                    const uint32_t u = convert_to_uint32(raw_input);
                    ::atomicAdd(&s_histogram[(u >> 24) & 0xFF], 1);
                }
            }
        }
        __syncthreads();
    }

#pragma unroll 4
    for (int round = 0; round < 4; ++round) {
        __shared__ int s_last_remain;
        const int r_idx = round % 2;
        const int _raw_num_input = s_num_input[r_idx];
        const int num_input = (_raw_num_input < SMEM_INPUT_SIZE) ? _raw_num_input : SMEM_INPUT_SIZE;

        run_cumsum();
        if (tx < RADIX && s_histogram[tx] > topk && s_histogram[tx + 1] <= topk) {
            s_threshold_bin_id = tx;
            s_num_input[r_idx ^ 1] = 0;
            s_last_remain = topk - s_histogram[tx + 1];
        }
        __syncthreads();

        const int tb = s_threshold_bin_id;
        topk -= s_histogram[tb + 1];

        if (topk == 0) {
            for (int i = tx; i < num_input; i += BLOCK_SIZE) {
                const int idx = s_input_idx[r_idx][i];
                const int offset = 24 - round * 8;
                const int bin = (convert_to_uint32(input[idx + row_start]) >> offset) & 0xFF;
                if (bin > tb) {
                    const int pos = ::atomicAdd(&s_counter, 1);
                    index[pos] = idx;
                }
            }
            __syncthreads();
            break;
        } else {
            __syncthreads();
            if (tx < RADIX + 1) s_histogram[tx] = 0;
            __syncthreads();
            for (int i = tx; i < num_input; i += BLOCK_SIZE) {
                const int idx = s_input_idx[r_idx][i];
                const float raw_input = input[idx + row_start];
                const int offset = 24 - round * 8;
                const int bin = (convert_to_uint32(raw_input) >> offset) & 0xFF;
                if (bin > tb) {
                    const int pos = ::atomicAdd(&s_counter, 1);
                    index[pos] = idx;
                } else if (bin == tb) {
                    if (round == 3) {
                        const int pos = ::atomicAdd(&s_last_remain, -1);
                        if (pos > 0) index[kTopK - pos] = idx;
                    } else {
                        const int pos = ::atomicAdd(&s_num_input[r_idx ^ 1], 1);
                        if (pos < SMEM_INPUT_SIZE) {
                            s_input_idx[r_idx ^ 1][pos] = idx;
                            const uint32_t u = convert_to_uint32(raw_input);
                            ::atomicAdd(&s_histogram[(u >> (offset - 8)) & 0xFF], 1);
                        }
                    }
                }
            }
            __syncthreads();
        }
    }
}

template <int kTopK>
__global__ __launch_bounds__(fast_topk_detail::kThreadsPerBlock) void fast_topk_kernel(
    const fast_topk_detail::FastTopKParams params) {
    const uint64_t bid = static_cast<uint64_t>(blockIdx.x);
    const int row_start = params.row_starts == nullptr ? 0 : params.row_starts[bid];
    const int length = params.lengths[bid];
    int32_t* indice = params.indices + bid * kTopK;
    const float* score = params.input + bid * params.input_stride;
    if (length <= kTopK) {
        naive_topk<kTopK>(score, indice, length);
    } else {
        radix_select_topk<kTopK>(score, indice, row_start, length);
    }
}
}  // namespace fast_topk_detail

extern "C" {
void launch_w4a16_gemv(const void* x, const void* qw, const void* sc, const void* qz, void* partial, void* y,
                       int M, int K, int N, int gs, int has_zp, int zp_bias, int split_k, int is_bf16, musaStream_t stream) {
    int n_pack = N >> 3;
    int mt = (M <= 1) ? 1 : ((M <= 2) ? 2 : 4);
    dim3 grid((n_pack + 127) >> 7, (M + mt - 1) / mt, split_k);
    if (is_bf16) {
        if (mt == 1) {
            w4a16_gemv_coalesced_kernel<__mt_bfloat16, 1><<<grid, 128, 0, stream>>>(
                (const __mt_bfloat16*)x, (const uint32_t*)qw, (const __mt_bfloat16*)sc, (const uint32_t*)qz,
                (float*)partial, (__mt_bfloat16*)y, M, K, N, gs, has_zp, zp_bias, split_k);
        } else if (mt == 2) {
            w4a16_gemv_coalesced_kernel<__mt_bfloat16, 2><<<grid, 128, 0, stream>>>(
                (const __mt_bfloat16*)x, (const uint32_t*)qw, (const __mt_bfloat16*)sc, (const uint32_t*)qz,
                (float*)partial, (__mt_bfloat16*)y, M, K, N, gs, has_zp, zp_bias, split_k);
        } else {
            w4a16_gemv_coalesced_kernel<__mt_bfloat16, 4><<<grid, 128, 0, stream>>>(
                (const __mt_bfloat16*)x, (const uint32_t*)qw, (const __mt_bfloat16*)sc, (const uint32_t*)qz,
                (float*)partial, (__mt_bfloat16*)y, M, K, N, gs, has_zp, zp_bias, split_k);
        }
        if (split_k > 1) {
            int total = M * N;
            w4a16_reduce_splitk_kernel<__mt_bfloat16><<<(total + 255) >> 8, 256, 0, stream>>>((const float*)partial, (__mt_bfloat16*)y, total, split_k);
        }
    } else {
        if (mt == 1) {
            w4a16_gemv_coalesced_kernel<__half, 1><<<grid, 128, 0, stream>>>(
                (const __half*)x, (const uint32_t*)qw, (const __half*)sc, (const uint32_t*)qz,
                (float*)partial, (__half*)y, M, K, N, gs, has_zp, zp_bias, split_k);
        } else if (mt == 2) {
            w4a16_gemv_coalesced_kernel<__half, 2><<<grid, 128, 0, stream>>>(
                (const __half*)x, (const uint32_t*)qw, (const __half*)sc, (const uint32_t*)qz,
                (float*)partial, (__half*)y, M, K, N, gs, has_zp, zp_bias, split_k);
        } else {
            w4a16_gemv_coalesced_kernel<__half, 4><<<grid, 128, 0, stream>>>(
                (const __half*)x, (const uint32_t*)qw, (const __half*)sc, (const uint32_t*)qz,
                (float*)partial, (__half*)y, M, K, N, gs, has_zp, zp_bias, split_k);
        }
        if (split_k > 1) {
            int total = M * N;
            w4a16_reduce_splitk_kernel<__half><<<(total + 255) >> 8, 256, 0, stream>>>((const float*)partial, (__half*)y, total, split_k);
        }
    }
}

void launch_w4a16_dequant(const void* qw, const void* sc, const void* qz, void* out,
                          int K, int N, int gs, int has_zp, int zp_bias, int is_bf16, musaStream_t stream) {
    int n_pack = N >> 3;
    if (gs >= 16 && (gs & 15) == 0) {
        dim3 grid((n_pack + 127) >> 7, (K + 15) >> 4);
        if (is_bf16)
            w4a16_dequant_2d_kernel<__mt_bfloat16, 16><<<grid, 128, 0, stream>>>((const uint32_t*)qw, (const __mt_bfloat16*)sc, (const uint32_t*)qz, (__mt_bfloat16*)out, K, N, gs, has_zp, zp_bias);
        else
            w4a16_dequant_2d_kernel<__half, 16><<<grid, 128, 0, stream>>>((const uint32_t*)qw, (const __half*)sc, (const uint32_t*)qz, (__half*)out, K, N, gs, has_zp, zp_bias);
    } else {
        dim3 grid((n_pack + 127) >> 7, K);
        if (is_bf16)
            w4a16_dequant_2d_kernel<__mt_bfloat16, 1><<<grid, 128, 0, stream>>>((const uint32_t*)qw, (const __mt_bfloat16*)sc, (const uint32_t*)qz, (__mt_bfloat16*)out, K, N, gs, has_zp, zp_bias);
        else
            w4a16_dequant_2d_kernel<__half, 1><<<grid, 128, 0, stream>>>((const uint32_t*)qw, (const __half*)sc, (const uint32_t*)qz, (__half*)out, K, N, gs, has_zp, zp_bias);
    }
}

void launch_fp8_block_gemv(const void* x, const void* w_fp8, const void* scales, void* y,
                           int M, int N, int K, int bn, int bk, int sk_stride, int is_bf16, musaStream_t stream) {
    if ((K & 15) == 0 && (bk & 15) == 0) {
        int mt = (M <= 1) ? 1 : ((M <= 2) ? 2 : 4);
        dim3 grid((N + 3) >> 2, (M + mt - 1) / mt);
        if (is_bf16) {
            if (mt == 1)      fp8_block_gemv_vec_kernel<__mt_bfloat16, 1><<<grid, 128, 0, stream>>>((const __mt_bfloat16*)x, (const uint8_t*)w_fp8, (const float*)scales, (__mt_bfloat16*)y, M, N, K, bn, bk, sk_stride);
            else if (mt == 2) fp8_block_gemv_vec_kernel<__mt_bfloat16, 2><<<grid, 128, 0, stream>>>((const __mt_bfloat16*)x, (const uint8_t*)w_fp8, (const float*)scales, (__mt_bfloat16*)y, M, N, K, bn, bk, sk_stride);
            else              fp8_block_gemv_vec_kernel<__mt_bfloat16, 4><<<grid, 128, 0, stream>>>((const __mt_bfloat16*)x, (const uint8_t*)w_fp8, (const float*)scales, (__mt_bfloat16*)y, M, N, K, bn, bk, sk_stride);
        } else {
            if (mt == 1)      fp8_block_gemv_vec_kernel<__half, 1><<<grid, 128, 0, stream>>>((const __half*)x, (const uint8_t*)w_fp8, (const float*)scales, (__half*)y, M, N, K, bn, bk, sk_stride);
            else if (mt == 2) fp8_block_gemv_vec_kernel<__half, 2><<<grid, 128, 0, stream>>>((const __half*)x, (const uint8_t*)w_fp8, (const float*)scales, (__half*)y, M, N, K, bn, bk, sk_stride);
            else              fp8_block_gemv_vec_kernel<__half, 4><<<grid, 128, 0, stream>>>((const __half*)x, (const uint8_t*)w_fp8, (const float*)scales, (__half*)y, M, N, K, bn, bk, sk_stride);
        }
        return;
    }
    dim3 grid((N + 3) >> 2, M);
    if (is_bf16)
        fp8_block_gemv_kernel<__mt_bfloat16><<<grid, 128, 0, stream>>>((const __mt_bfloat16*)x, (const uint8_t*)w_fp8, (const float*)scales, (__mt_bfloat16*)y, M, N, K, bn, bk, sk_stride);
    else
        fp8_block_gemv_kernel<__half><<<grid, 128, 0, stream>>>((const __half*)x, (const uint8_t*)w_fp8, (const float*)scales, (__half*)y, M, N, K, bn, bk, sk_stride);
}

void launch_fp8_block_dequant(const void* w_fp8, const void* scales, void* out,
                              int N, int K, int bn, int bk, int sk_stride, int is_bf16, musaStream_t stream) {
    if ((K & 15) == 0 && (bk & 15) == 0) {
        dim3 grid(((K >> 4) + 127) >> 7, N);
        if (is_bf16)
            fp8_block_dequant_vec16_kernel<__mt_bfloat16><<<grid, 128, 0, stream>>>((const uint8_t*)w_fp8, (const float*)scales, (__mt_bfloat16*)out, N, K, bn, bk, sk_stride);
        else
            fp8_block_dequant_vec16_kernel<__half><<<grid, 128, 0, stream>>>((const uint8_t*)w_fp8, (const float*)scales, (__half*)out, N, K, bn, bk, sk_stride);
        return;
    }
    dim3 grid(((K >> 2) + 127) >> 7, N);
    if (is_bf16)
        fp8_block_dequant_kernel<__mt_bfloat16><<<grid, 128, 0, stream>>>((const uint8_t*)w_fp8, (const float*)scales, (__mt_bfloat16*)out, N, K, bn, bk, sk_stride);
    else
        fp8_block_dequant_kernel<__half><<<grid, 128, 0, stream>>>((const uint8_t*)w_fp8, (const float*)scales, (__half*)out, N, K, bn, bk, sk_stride);
}

void launch_fp8_moe_gemv(const void* x, const void* w_fp8, const void* scales,
                         const void* topk_ids, const void* expert_map, const void* topk_weights,
                         void* out, int E, int M, int topk, int N, int K,
                         int bn, int bk, int sn_stride, int sk_stride,
                         int x_mode, int scale_mode, int is_bf16, musaStream_t stream) {
    if ((K & 15) == 0 && (scale_mode != 0 || (bk & 15) == 0)) {
        if (K <= 1024) {
            dim3 grid((N + 7) >> 3, M * topk);
            if (is_bf16)
                fp8_moe_gemv_subwarp_kernel<__mt_bfloat16, 16><<<grid, 128, 0, stream>>>(
                    (const __mt_bfloat16*)x, (const uint8_t*)w_fp8, (const float*)scales,
                    (const int32_t*)topk_ids, (const int32_t*)expert_map, (const float*)topk_weights,
                    (__mt_bfloat16*)out, E, M, topk, N, K, bn, bk, sn_stride, sk_stride, x_mode, scale_mode);
            else
                fp8_moe_gemv_subwarp_kernel<__half, 16><<<grid, 128, 0, stream>>>(
                    (const __half*)x, (const uint8_t*)w_fp8, (const float*)scales,
                    (const int32_t*)topk_ids, (const int32_t*)expert_map, (const float*)topk_weights,
                    (__half*)out, E, M, topk, N, K, bn, bk, sn_stride, sk_stride, x_mode, scale_mode);
            return;
        }
        dim3 grid((N + 3) >> 2, M * topk);
        if (is_bf16)
            fp8_moe_gemv_subwarp_kernel<__mt_bfloat16, 32><<<grid, 128, 0, stream>>>(
                (const __mt_bfloat16*)x, (const uint8_t*)w_fp8, (const float*)scales,
                (const int32_t*)topk_ids, (const int32_t*)expert_map, (const float*)topk_weights,
                (__mt_bfloat16*)out, E, M, topk, N, K, bn, bk, sn_stride, sk_stride, x_mode, scale_mode);
        else
            fp8_moe_gemv_subwarp_kernel<__half, 32><<<grid, 128, 0, stream>>>(
                (const __half*)x, (const uint8_t*)w_fp8, (const float*)scales,
                (const int32_t*)topk_ids, (const int32_t*)expert_map, (const float*)topk_weights,
                (__half*)out, E, M, topk, N, K, bn, bk, sn_stride, sk_stride, x_mode, scale_mode);
        return;
    }
    dim3 grid((N + 3) >> 2, M * topk);
    if (is_bf16)
        fp8_moe_gemv_kernel<__mt_bfloat16><<<grid, 128, 0, stream>>>(
            (const __mt_bfloat16*)x, (const uint8_t*)w_fp8, (const float*)scales,
            (const int32_t*)topk_ids, (const int32_t*)expert_map, (const float*)topk_weights,
            (__mt_bfloat16*)out, E, M, topk, N, K, bn, bk, sn_stride, sk_stride, x_mode, scale_mode);
    else
        fp8_moe_gemv_kernel<__half><<<grid, 128, 0, stream>>>(
            (const __half*)x, (const uint8_t*)w_fp8, (const float*)scales,
            (const int32_t*)topk_ids, (const int32_t*)expert_map, (const float*)topk_weights,
            (__half*)out, E, M, topk, N, K, bn, bk, sn_stride, sk_stride, x_mode, scale_mode);
}

void launch_fp8_scale_dequant(const void* w_fp8, const void* scales, void* out,
                              int N, int K, int per_channel, int is_bf16, musaStream_t stream) {
    if ((K & 15) == 0) {
        dim3 grid(((K >> 4) + 127) >> 7, N);
        if (is_bf16)
            fp8_scale_dequant_vec16_kernel<__mt_bfloat16><<<grid, 128, 0, stream>>>((const uint8_t*)w_fp8, (const float*)scales, (__mt_bfloat16*)out, N, K, per_channel);
        else
            fp8_scale_dequant_vec16_kernel<__half><<<grid, 128, 0, stream>>>((const uint8_t*)w_fp8, (const float*)scales, (__half*)out, N, K, per_channel);
        return;
    }
    dim3 grid(((K >> 2) + 127) >> 7, N);
    if (is_bf16)
        fp8_scale_dequant_kernel<__mt_bfloat16><<<grid, 128, 0, stream>>>((const uint8_t*)w_fp8, (const float*)scales, (__mt_bfloat16*)out, N, K, per_channel);
    else
        fp8_scale_dequant_kernel<__half><<<grid, 128, 0, stream>>>((const uint8_t*)w_fp8, (const float*)scales, (__half*)out, N, K, per_channel);
}

void launch_mxfp8_dequant(const void* w_fp8, const void* ue8m0_scales, void* out,
                          int N, int K, int is_bf16, musaStream_t stream) {
    int64_t total4 = ((int64_t)N * K) >> 2;
    int blocks = (int)((total4 + 255) / 256);
    if (is_bf16)
        mxfp8_dequant_kernel<__mt_bfloat16><<<blocks, 256, 0, stream>>>((const uint8_t*)w_fp8, (const uint8_t*)ue8m0_scales, (__mt_bfloat16*)out, N, K);
    else
        mxfp8_dequant_kernel<__half><<<blocks, 256, 0, stream>>>((const uint8_t*)w_fp8, (const uint8_t*)ue8m0_scales, (__half*)out, N, K);
}

int launch_qsa_fast_topk(const void* score, const void* row_starts, void* indices,
                         const void* lengths, int rows, int64_t input_stride, int topk, musaStream_t stream) {
    if (rows <= 0) return 0;
    fast_topk_detail::FastTopKParams params{
        static_cast<const float*>(score),
        static_cast<const int32_t*>(row_starts),
        static_cast<int32_t*>(indices),
        static_cast<const int32_t*>(lengths),
        input_stride
    };
    if (topk == 512) {
        fast_topk_detail::fast_topk_kernel<512>
            <<<static_cast<unsigned>(rows), fast_topk_detail::kThreadsPerBlock,
               fast_topk_detail::kSmemBytes, stream>>>(params);
        return 0;
    } else if (topk == 2048) {
        fast_topk_detail::fast_topk_kernel<2048>
            <<<static_cast<unsigned>(rows), fast_topk_detail::kThreadsPerBlock,
               fast_topk_detail::kSmemBytes, stream>>>(params);
        return 0;
    }
    return -1;
}
}
