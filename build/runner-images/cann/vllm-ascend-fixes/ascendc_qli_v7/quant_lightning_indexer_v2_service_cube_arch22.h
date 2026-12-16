/**
 * Copyright (c) 2026 Huawei Technologies Co., Ltd.
 * AscendC QLI v7 Stage 7 Cube Service (arch22):
 * - TRUE ZERO-BUBBLE 4-PIPE STEADY-STATE PIPELINE on S1G_L0=64, S2_L0=128:
 *   * 4-slot L0C (128KB = 2x32KB cQK + 2x32KB cWS) — cWS holds ALL 4 Q rows x 128 K!
 *   * 4-slot L0B (64KB  = 2x16KB l0bK + 2x16KB l0bS) — ZERO contention between LoadKey(b+1) and LoadS(b-1)!
 *   * 8-slot sL1 (128KB = 2 banks x 4 Q-slots x 16KB) — Block b FixpSToL1 overlaps Block b-1 LoadSToL0b!
 *   * 4-slot Key L1 (64KB = 4x16KB) — 2-ahead MTE2 key prefetch!
 *   * Permanent L0A pinning of Q0..Q3 (32KB) and W0..W3 (8KB)!
 *   * Fast LoadData2D(ifTranspose=true, srcStride=4, repeat=8) for sL1 -> L0B!
 *   * 1-to-1 128-token sub-block skip granularity for mode=2 (2x finer than Stage 6b)!
 */
#ifndef QUANT_LIGHTNING_INDEXER_V2_SERVICE_CUBE_H
#define QUANT_LIGHTNING_INDEXER_V2_SERVICE_CUBE_H

#include "kernel_operator.h"
#include "kernel_operator_list_tensor_intf.h"
#include "kernel_tiling/kernel_tiling.h"
#include "lib/matmul_intf.h"
#include "lib/matrix/matmul/tiling.h"
#include "quant_lightning_indexer_v2_common_arch22.h"

namespace QLIV2Kernel {
using namespace QLIV2Common;

struct S2BlockDesc {
    uint16_t gmOff;
    uint16_t realSize;
};

template <typename QLIV2T>
class QLIV2Matmul {
public:
    using Q_T = typename QLIV2T::queryType;
    using K_T = typename QLIV2T::keyType;

    __aicore__ inline QLIV2Matmul(){};
    __aicore__ inline void InitBuffers(TPipe *pipe);
    __aicore__ inline void InitMm1GlobalTensor(const GlobalTensor<int32_t> &blkTableGm, const GlobalTensor<K_T> &keyGm,
                                               const GlobalTensor<Q_T> &queryGm, const GlobalTensor<float> &mm1ResGm,
                                               const GlobalTensor<half> &weightWorkspaceGm);
    __aicore__ inline void InitParams(const ConstInfo &constInfo);
    __aicore__ inline void AllocEventID();
    __aicore__ inline void FreeEventID();
    __aicore__ inline void ComputeMm1(const QLIV2Common::RunInfo &runInfo);
    __aicore__ inline void InitMode2BitmapGm(const GlobalTensor<int32_t> &mode2BitmapGm);
    __aicore__ inline void SyncMode2Bitmap(uint32_t bitmapSlot);
    __aicore__ inline bool ShouldSkipMode2Tile(uint32_t bitmapSlot, uint32_t s2Idx);
    __aicore__ inline uint16_t GetMode2SubMask(uint32_t bitmapSlot, uint32_t s2Idx);

    static constexpr IsResetLoad3dConfig LOAD3DV2_CONFIG = {true, true};
    static constexpr uint64_t DOUBLE_BUF_NUM = 2;
    static constexpr uint64_t KEY_BUF_NUM = 2;
    static constexpr uint64_t SL1_BUF_NUM = 8; // 2 banks x 4 Q-slots

    // Match Stage 6b's proven non-colliding per-pipe-pair Event ID ranges on Ascend 910B
    static constexpr uint32_t KEY_MTE1_MTE2_EVENT = EVENT_ID2;      // 2, 3
    static constexpr uint32_t QW_MTE1_MTE2_EVENT = EVENT_ID5;       // 5, 6
    static constexpr uint32_t KEY_MTE2_MTE1_EVENT = EVENT_ID0;      // 0, 1
    static constexpr uint32_t QW_MTE2_MTE1_EVENT = EVENT_ID3;       // 3

    static constexpr uint32_t L0A_PIN_M_MTE1_EVENT = EVENT_ID0;     // 0
    static constexpr uint32_t L0BK_M_MTE1_EVENT = EVENT_ID3;        // 3, 4
    static constexpr uint32_t L0BS_M_MTE1_EVENT = EVENT_ID5;        // 5, 6

    static constexpr uint32_t L0BK_MTE1_M_EVENT = EVENT_ID2;        // 2, 3
    static constexpr uint32_t L0BS_MTE1_M_EVENT = EVENT_ID4;        // 4, 5

    static constexpr uint32_t L0CQK_M_FIX_EVENT = EVENT_ID0;        // 0, 1
    static constexpr uint32_t L0CWS_M_FIX_EVENT = EVENT_ID2;        // 2, 3
    static constexpr uint32_t L0CQK_FIX_M_EVENT = EVENT_ID2;        // 2, 3
    static constexpr uint32_t L0CWS_FIX_M_EVENT = EVENT_ID4;        // 4, 5

    static constexpr uint32_t SL1_FIRST_FIX_MTE1_EVENT = EVENT_ID4; // 4, 5 (per bank)
    static constexpr uint32_t SL1_REST_FIX_MTE1_EVENT = EVENT_ID6;  // 6, 7 (per bank)
    static constexpr uint32_t SL1_BANK_MTE1_FIX_EVENT = EVENT_ID1;  // 1, 2 (per bank)

    static constexpr uint64_t S8_BLOCK_CUBE = 32;
    static constexpr uint64_t D_BASIC_BLOCK = 128;
    static constexpr uint64_t S1G_BASIC_BLOCK_L1 = 256;
    static constexpr uint64_t S1G_BASIC_BLOCK_L0 = 64;
    static constexpr uint64_t S2_BASIC_BLOCK_L0 = 128;

    static constexpr uint64_t QUERY_BUFFER_OFFSET = S1G_BASIC_BLOCK_L1 * D_BASIC_BLOCK;   // 32KB
    static constexpr uint64_t KEY_BUFFER_OFFSET = S2_BASIC_BLOCK_L0 * D_BASIC_BLOCK;      // 16KB
    static constexpr uint64_t SL1_BUFFER_OFFSET = S1G_BASIC_BLOCK_L0 * S2_BASIC_BLOCK_L0; // 8192 fp16 = 16KB
    static constexpr uint64_t WEIGHT_BUFFER_OFFSET = S1G_BASIC_BLOCK_L1 * BLOCK_CUBE;     // 4096 fp16 = 8KB

    static constexpr uint64_t L0A_Q_SLOT_S8 = S1G_BASIC_BLOCK_L0 * D_BASIC_BLOCK;         // 8KB per Q slot
    static constexpr uint64_t L0A_WEIGHT_BASE_FP16 = 16 * 1024;                           // byte 32768 in 64KB L0A
    static constexpr uint64_t L0B_SLOT_S8 = 16 * 1024;                                    // 16KB per L0B slot (4 slots)
    static constexpr uint64_t L0B_SLOT_FP16 = 8 * 1024;                                   // 16KB per L0B slot (4 slots)
    static constexpr uint64_t L0C_SLOT_ELEM = 8 * 1024;                                   // 32KB per L0C slot (4 slots)
    static constexpr uint64_t L0C_WS_ROW_STRIDE_FP32 = BLOCK_CUBE * S2_BASIC_BLOCK_L0;    // 16*128 = 2048 fp32 = 8KB

private:
    __aicore__ inline void WeightDmaCopy(uint64_t s1gL1RealSize, const QLIV2Common::RunInfo &runInfo);
    __aicore__ inline void QueryNd2Nz(uint64_t s1gL1RealSize, const QLIV2Common::RunInfo &runInfo);
    __aicore__ inline void KeyNd2NzForPA(uint64_t bufSlot, uint64_t s2L1RealSize, uint64_t s2GmOffset,
                                         const QLIV2Common::RunInfo &runInfo);
    __aicore__ inline void KeyNd2Nz(uint64_t bufSlot, uint64_t s2L1RealSize, uint64_t s2GmOffset,
                                    const QLIV2Common::RunInfo &runInfo);
    __aicore__ inline void IssueKeyLoad(uint64_t loadIdx, uint64_t s2GmOff, uint64_t s2L0RealSize,
                                        const QLIV2Common::RunInfo &runInfo);
    __aicore__ inline void PinQueryAndWeightToL0a(uint64_t s1L0LoopCnt, const int64_t s1gL0RealSize[4],
                                                  const QLIV2Common::RunInfo &runInfo);
    __aicore__ inline void LoadKeyToL0b(uint64_t s2L0RealSize, uint64_t keyBufSlot, uint64_t l0bSlot);
    __aicore__ inline void LoadSToL0b(uint64_t s2L0RealSize, uint64_t sL1Slot, uint64_t mStartPt, uint64_t l0bSlot);
    __aicore__ inline void FixpSToL1(uint64_t s1gL0RealSize, uint64_t s2L0RealSize, uint64_t cSlot, uint64_t sL1Slot);
    __aicore__ inline void ComputeQk(uint64_t s1gL0RealSize, uint64_t s2L0RealSize, uint64_t qL0aSlot,
                                     uint64_t kL0bSlot, uint64_t cSlot);
    __aicore__ inline void ComputeWsRow(uint64_t s2L0RealSize, uint64_t rowIdx, uint64_t weightGroupIdx,
                                        uint64_t sL0bSlot, uint64_t wsCSlotIdx);
    __aicore__ inline void FixpResToGm(uint64_t totalRows, uint64_t s2L0RealSize, uint64_t s2GmOff,
                                       uint64_t wsCSlotIdx, const QLIV2Common::RunInfo &runInfo);

    static constexpr LI_LAYOUT Q_LAYOUT_T = QLIV2T::layout;
    static constexpr LI_LAYOUT K_LAYOUT_T = QLIV2T::keyLayout;
    GlobalTensor<int32_t> blkTableGm_;
    GlobalTensor<K_T> keyGm_;
    GlobalTensor<Q_T> queryGm_;
    GlobalTensor<half> weightGm_;
    GlobalTensor<float> mm1ResGm_;
    GlobalTensor<int32_t> mode2BitmapGm_;

    TBuf<TPosition::A1> bufQL1_;
    LocalTensor<Q_T> queryL1_;
    TBuf<TPosition::B1> bufKeyL1_;
    LocalTensor<K_T> keyL1_;
    TBuf<TPosition::A1> bufWeightL1_;
    LocalTensor<half> weightL1_;
    TBuf<TPosition::B1> bufSL1_;
    LocalTensor<half> sL1_;

    TBuf<TPosition::A2> bufL0A_;
    LocalTensor<Q_T> l0a_;
    TBuf<TPosition::B2> bufL0B_;
    LocalTensor<K_T> l0b_;

    TBuf<TPosition::CO1> bufL0C_;
    LocalTensor<int32_t> cL0_;

    uint64_t keyL1LoadIdx_ = 0;
    uint64_t keyL1BufIdx_ = 0;
    uint64_t qwL1Mte2BufIdx_ = 0;

    bool mode2SkipEnable_[2] = {false, false};
    uint64_t gBlocks16_ = 4;
    uint64_t groupStepFp16_ = 1024;
    uint64_t s1BaseCount_ = 4;
    uint64_t rowsPerQSlot_ = 1;

    ConstInfo constInfo_;
};

template <typename QLIV2T>
__aicore__ inline void QLIV2Matmul<QLIV2T>::InitParams(const ConstInfo &constInfo)
{
    constInfo_ = constInfo;
    gBlocks16_ = (constInfo_.gSize + BLOCK_CUBE - 1) >> 4;
    groupStepFp16_ = gBlocks16_ * BLOCK_CUBE * BLOCK_CUBE;
    s1BaseCount_ = (constInfo_.gSize > 0) ? (constInfo_.mBaseSize / constInfo_.gSize) : 4;
    rowsPerQSlot_ = (constInfo_.gSize > 0) ? (S1G_BASIC_BLOCK_L0 / constInfo_.gSize) : 1;
}

template <typename QLIV2T>
__aicore__ inline void QLIV2Matmul<QLIV2T>::InitMode2BitmapGm(const GlobalTensor<int32_t> &mode2BitmapGm)
{
    mode2BitmapGm_ = mode2BitmapGm;
}

template <typename QLIV2T>
__aicore__ inline void QLIV2Matmul<QLIV2T>::SyncMode2Bitmap(uint32_t bitmapSlot)
{
    uint32_t base0 = (bitmapSlot * 2U) * ConstInfo::MODE2_BITMAP_STRIDE_I32;
    uint32_t base1 = (bitmapSlot * 2U + 1U) * ConstInfo::MODE2_BITMAP_STRIDE_I32;
    AscendC::DataCacheCleanAndInvalid<int32_t, AscendC::CacheLine::ENTIRE_DATA_CACHE, AscendC::DcciDst::CACHELINE_OUT>(
        mode2BitmapGm_[base0]);
    mode2SkipEnable_[bitmapSlot] =
        (mode2BitmapGm_.GetValue(base0) != 0) && (mode2BitmapGm_.GetValue(base1) != 0);
}

template <typename QLIV2T>
__aicore__ inline bool QLIV2Matmul<QLIV2T>::ShouldSkipMode2Tile(uint32_t bitmapSlot, uint32_t s2Idx)
{
    if (!mode2SkipEnable_[bitmapSlot] || s2Idx >= ConstInfo::MODE2_MAX_TILES) {
        return false;
    }
    uint32_t off = ConstInfo::MODE2_BITMAP_DATA_OFF + (s2Idx >> 1);
    uint32_t base0 = (bitmapSlot * 2U) * ConstInfo::MODE2_BITMAP_STRIDE_I32;
    uint32_t base1 = (bitmapSlot * 2U + 1U) * ConstInfo::MODE2_BITMAP_STRIDE_I32;
    uint32_t packed = static_cast<uint32_t>(mode2BitmapGm_.GetValue(base0 + off)) |
                      static_cast<uint32_t>(mode2BitmapGm_.GetValue(base1 + off));
    uint16_t subMask = static_cast<uint16_t>((packed >> ((s2Idx & 1U) << 4)) & 0xFFFFU);
    return subMask == 0U;
}

template <typename QLIV2T>
__aicore__ inline uint16_t QLIV2Matmul<QLIV2T>::GetMode2SubMask(uint32_t bitmapSlot, uint32_t s2Idx)
{
    if (!mode2SkipEnable_[bitmapSlot] || s2Idx >= ConstInfo::MODE2_MAX_TILES) {
        return 0xFFFFU;
    }
    uint32_t off = ConstInfo::MODE2_BITMAP_DATA_OFF + (s2Idx >> 1);
    uint32_t base0 = (bitmapSlot * 2U) * ConstInfo::MODE2_BITMAP_STRIDE_I32;
    uint32_t base1 = (bitmapSlot * 2U + 1U) * ConstInfo::MODE2_BITMAP_STRIDE_I32;
    uint32_t packed = static_cast<uint32_t>(mode2BitmapGm_.GetValue(base0 + off)) |
                      static_cast<uint32_t>(mode2BitmapGm_.GetValue(base1 + off));
    return static_cast<uint16_t>((packed >> ((s2Idx & 1U) << 4)) & 0xFFFFU);
}

template <typename QLIV2T>
__aicore__ inline void QLIV2Matmul<QLIV2T>::InitBuffers(TPipe *pipe)
{
    pipe->InitBuffer(bufQL1_, DOUBLE_BUF_NUM * S1G_BASIC_BLOCK_L1 * D_BASIC_BLOCK * sizeof(Q_T));      // 64KB
    queryL1_ = bufQL1_.Get<Q_T>();
    pipe->InitBuffer(bufKeyL1_, KEY_BUF_NUM * S2_BASIC_BLOCK_L0 * D_BASIC_BLOCK * sizeof(K_T));        // 64KB (4x16KB)
    keyL1_ = bufKeyL1_.Get<K_T>();

    pipe->InitBuffer(bufWeightL1_, DOUBLE_BUF_NUM * S1G_BASIC_BLOCK_L1 * BLOCK_CUBE * sizeof(half));   // 16KB
    weightL1_ = bufWeightL1_.Get<half>();
    pipe->InitBuffer(bufSL1_, SL1_BUF_NUM * S2_BASIC_BLOCK_L0 * S1G_BASIC_BLOCK_L0 * sizeof(half));    // 128KB (8x16KB)
    sL1_ = bufSL1_.Get<half>();

    pipe->InitBuffer(bufL0A_, 64 * 1024);
    l0a_ = bufL0A_.Get<Q_T>();
    pipe->InitBuffer(bufL0B_, 64 * 1024);
    l0b_ = bufL0B_.Get<K_T>();

    pipe->InitBuffer(bufL0C_, 128 * 1024);
    cL0_ = bufL0C_.Get<int32_t>();
}

template <typename QLIV2T>
__aicore__ inline void QLIV2Matmul<QLIV2T>::InitMm1GlobalTensor(const GlobalTensor<int32_t> &blkTableGm,
                                                                const GlobalTensor<K_T> &keyGm,
                                                                const GlobalTensor<Q_T> &queryGm,
                                                                const GlobalTensor<float> &mm1ResGm,
                                                                const GlobalTensor<half> &weightWorkspaceGm)
{
    blkTableGm_ = blkTableGm;
    keyGm_ = keyGm;
    queryGm_ = queryGm;
    mm1ResGm_ = mm1ResGm;
    weightGm_ = weightWorkspaceGm;
}

template <typename QLIV2T>
__aicore__ inline void QLIV2Matmul<QLIV2T>::IssueKeyLoad(uint64_t loadIdx, uint64_t s2GmOff, uint64_t s2L0RealSize,
                                                         const QLIV2Common::RunInfo &runInfo)
{
    uint64_t slot = loadIdx & 1ULL;
    WaitFlag<HardEvent::MTE1_MTE2>(KEY_MTE1_MTE2_EVENT + slot);
    if constexpr (K_LAYOUT_T == LI_LAYOUT::PA_BBND) {
        KeyNd2NzForPA(slot, s2L0RealSize, runInfo.s2Idx * constInfo_.s2BaseSize + s2GmOff, runInfo);
    } else {
        KeyNd2Nz(slot, s2L0RealSize, s2GmOff, runInfo);
    }
    SetFlag<HardEvent::MTE2_MTE1>(KEY_MTE2_MTE1_EVENT + slot);
}

template <typename QLIV2T>
__aicore__ inline void QLIV2Matmul<QLIV2T>::PinQueryAndWeightToL0a(uint64_t s1L0LoopCnt,
                                                                   const int64_t s1gL0RealSize[4],
                                                                   const QLIV2Common::RunInfo &runInfo)
{
    uint64_t qwSlot = qwL1Mte2BufIdx_ & 1ULL;
    WaitFlag<HardEvent::MTE1_MTE2>(QW_MTE1_MTE2_EVENT + qwSlot);
    QueryNd2Nz(runInfo.actMBaseSize, runInfo);
    WeightDmaCopy(runInfo.actMBaseSize, runInfo);
    SetFlag<HardEvent::MTE2_MTE1>(QW_MTE2_MTE1_EVENT);
    WaitFlag<HardEvent::MTE2_MTE1>(QW_MTE2_MTE1_EVENT);

    WaitFlag<HardEvent::M_MTE1>(L0A_PIN_M_MTE1_EVENT);

    for (uint64_t qSlot = 0; qSlot < s1L0LoopCnt; qSlot++) {
        LoadData3DParamsV2<Q_T> loadData3DParams;
        loadData3DParams.l1H = (runInfo.actMBaseSize + 15ULL) >> 4;
        loadData3DParams.l1W = BLOCK_CUBE;
        loadData3DParams.channelSize = constInfo_.headDim;
        loadData3DParams.padList[0] = 0;
        loadData3DParams.padList[1] = 0;
        loadData3DParams.padList[2] = 0;
        loadData3DParams.padList[3] = 255;
        loadData3DParams.mExtension = (static_cast<uint64_t>(s1gL0RealSize[qSlot]) + 15ULL) & ~15ULL;
        loadData3DParams.kExtension = constInfo_.headDim;
        loadData3DParams.mStartPt = qSlot * S1G_BASIC_BLOCK_L0;
        loadData3DParams.kStartPt = 0;
        loadData3DParams.strideW = 1;
        loadData3DParams.strideH = 1;
        loadData3DParams.filterW = 1;
        loadData3DParams.filterSizeW = (1 >> 8) & 255;
        loadData3DParams.filterH = 1;
        loadData3DParams.filterSizeH = (1 >> 8) & 255;
        loadData3DParams.dilationFilterW = 1;
        loadData3DParams.dilationFilterH = 1;
        loadData3DParams.enTranspose = 0;
        loadData3DParams.fMatrixCtrl = 0;
        LoadData<Q_T, LOAD3DV2_CONFIG>(l0a_[qSlot * L0A_Q_SLOT_S8],
                                       queryL1_[qwSlot * QUERY_BUFFER_OFFSET], loadData3DParams);
    }

    uint64_t numGroups = CeilDiv(static_cast<uint64_t>(runInfo.actMBaseSize), constInfo_.gSize);
    LoadData2DParams loadWParams;
    loadWParams.startIndex = 0;
    loadWParams.repeatTimes = static_cast<uint8_t>(gBlocks16_);
    loadWParams.srcStride = 1;
    loadWParams.dstGap = 0;
    loadWParams.ifTranspose = true;
    for (uint64_t gIdx = 0; gIdx < numGroups; gIdx++) {
        LoadData(l0a_.template ReinterpretCast<half>()[L0A_WEIGHT_BASE_FP16 + gIdx * groupStepFp16_],
                 weightL1_[qwSlot * WEIGHT_BUFFER_OFFSET + (gIdx * constInfo_.gSize) * BLOCK_CUBE], loadWParams);
    }

    SetFlag<HardEvent::MTE1_MTE2>(QW_MTE1_MTE2_EVENT + qwSlot);
    qwL1Mte2BufIdx_++;
}

template <typename QLIV2T>
__aicore__ inline void QLIV2Matmul<QLIV2T>::LoadKeyToL0b(uint64_t s2L0RealSize, uint64_t keyBufSlot, uint64_t l0bSlot)
{
    LoadData2DParams loadData2DParams;
    loadData2DParams.startIndex = 0;
    loadData2DParams.repeatTimes = static_cast<uint8_t>(((s2L0RealSize + 15ULL) >> 4) * (constInfo_.headDim >> 5));
    loadData2DParams.srcStride = 1;
    loadData2DParams.dstGap = 0;
    loadData2DParams.ifTranspose = false;
    LoadData(l0b_[l0bSlot * L0B_SLOT_S8], keyL1_[keyBufSlot * KEY_BUFFER_OFFSET], loadData2DParams);
}

template <typename QLIV2T>
__aicore__ inline void QLIV2Matmul<QLIV2T>::LoadSToL0b(uint64_t s2L0RealSize, uint64_t sL1Slot, uint64_t mStartPt,
                                                       uint64_t l0bSlot)
{
    uint64_t n1Cnt = (s2L0RealSize + 15ULL) >> 4;
    uint64_t m1Start = mStartPt >> 4;
    LoadData2DParams p;
    p.startIndex = 0;
    p.repeatTimes = static_cast<uint8_t>(n1Cnt);
    p.srcStride = static_cast<uint16_t>(S1G_BASIC_BLOCK_L0 >> 4); // 4 fractals
    p.dstGap = 0;
    p.ifTranspose = true;
    LocalTensor<half> dstBase = l0b_.template ReinterpretCast<half>()[l0bSlot * L0B_SLOT_FP16];
    LocalTensor<half> srcBase = sL1_[sL1Slot * SL1_BUFFER_OFFSET];
    uint64_t dstStep = n1Cnt << 8;
    for (uint64_t k1 = 0; k1 < gBlocks16_; k1++) {
        LoadData(dstBase[k1 * dstStep], srcBase[(m1Start + k1) << 8], p);
    }
}

template <typename QLIV2T>
__aicore__ inline void QLIV2Matmul<QLIV2T>::ComputeQk(uint64_t s1gL0RealSize, uint64_t s2L0RealSize, uint64_t qL0aSlot,
                                                      uint64_t kL0bSlot, uint64_t cSlot)
{
    MmadParams mmadParams;
    mmadParams.m = (s1gL0RealSize + 15ULL) & ~15ULL;
    mmadParams.n = s2L0RealSize;
    mmadParams.k = constInfo_.headDim;
    mmadParams.cmatrixInitVal = true;
    mmadParams.cmatrixSource = false;
    Mmad(cL0_[cSlot * L0C_SLOT_ELEM], l0a_[qL0aSlot * L0A_Q_SLOT_S8], l0b_[kL0bSlot * L0B_SLOT_S8], mmadParams);
    if ((mmadParams.m >> 4) * ((s2L0RealSize + 15ULL) >> 4) < 10ULL) {
        PipeBarrier<PIPE_M>();
    }
}

template <typename QLIV2T>
__aicore__ inline void QLIV2Matmul<QLIV2T>::FixpSToL1(uint64_t s1gL0RealSize, uint64_t s2L0RealSize, uint64_t cSlot,
                                                      uint64_t sL1Slot)
{
    DataCopyCO12DstParams params;
    params.mSize = (s1gL0RealSize + 15ULL) & ~15ULL;
    params.nSize = (s2L0RealSize + 15ULL) & ~15ULL;
    params.dstStride = S1G_BASIC_BLOCK_L0; // 64 (4 fractals)
    params.srcStride = params.mSize;
    params.quantPre = QuantMode_t::DEQF16;
    params.reluPre = 1;
    params.channelSplit = 0;
    params.nz2ndEn = 0;
    DataCopy(sL1_[sL1Slot * SL1_BUFFER_OFFSET], cL0_[cSlot * L0C_SLOT_ELEM], params);
}

template <typename QLIV2T>
__aicore__ inline void QLIV2Matmul<QLIV2T>::ComputeWsRow(uint64_t s2L0RealSize, uint64_t rowIdx,
                                                         uint64_t weightGroupIdx, uint64_t sL0bSlot,
                                                         uint64_t wsCSlotIdx)
{
    MmadParams mmadParams;
    mmadParams.m = BLOCK_CUBE;
    mmadParams.n = s2L0RealSize;
    mmadParams.k = constInfo_.gSize;
    mmadParams.cmatrixInitVal = true;
    mmadParams.cmatrixSource = false;
    Mmad(cL0_.template ReinterpretCast<float>()[wsCSlotIdx * L0C_SLOT_ELEM + rowIdx * L0C_WS_ROW_STRIDE_FP32],
         l0a_.template ReinterpretCast<half>()[L0A_WEIGHT_BASE_FP16 + weightGroupIdx * groupStepFp16_],
         l0b_.template ReinterpretCast<half>()[sL0bSlot * L0B_SLOT_FP16], mmadParams);
}

template <typename QLIV2T>
__aicore__ inline void QLIV2Matmul<QLIV2T>::FixpResToGm(uint64_t totalRows, uint64_t s2L0RealSize, uint64_t s2GmOff,
                                                        uint64_t wsCSlotIdx, const QLIV2Common::RunInfo &runInfo)
{
    AscendC::DataCopyCO12DstParams intriParams;
    intriParams.mSize = 1;
    intriParams.nSize = s2L0RealSize;
    intriParams.dstStride = constInfo_.s2BaseSize;
    intriParams.srcStride = 16;
    intriParams.quantPre = QuantMode_t::NoQuant;
    intriParams.nz2ndEn = true;
    intriParams.reluPre = 0;
    // Each row sits 16*128 = 2048 fp32 elements (= 8 fractals of 256) apart in cWS
    AscendC::SetFixpipeNz2ndFlag(totalRows, 8, 2048);
    AscendC::DataCopy(mm1ResGm_[(runInfo.loop & 1U) * s1BaseCount_ * constInfo_.s2BaseSize + s2GmOff],
                      cL0_.template ReinterpretCast<float>()[wsCSlotIdx * L0C_SLOT_ELEM], intriParams);
}

template <typename QLIV2T>
__aicore__ inline void QLIV2Matmul<QLIV2T>::ComputeMm1(const QLIV2Common::RunInfo &runInfo)
{
    uint64_t s1L0LoopCnt = (runInfo.actMBaseSize + S1G_BASIC_BLOCK_L0 - 1) >> 6;
    int64_t s1gL0RealSize[4];
    uint64_t rem = runInfo.actMBaseSize;
    for (uint64_t i = 0; i < s1L0LoopCnt; i++) {
        uint64_t sz = (rem > S1G_BASIC_BLOCK_L0) ? S1G_BASIC_BLOCK_L0 : rem;
        s1gL0RealSize[i] = static_cast<int64_t>(sz);
        rem -= sz;
    }
    uint64_t totalRows = CeilDiv(static_cast<uint64_t>(runInfo.actMBaseSize), constInfo_.gSize);

    if (runInfo.isFirstS2InnerLoop) {
        SetFixpipePreQuantFlag(0x3a800000);
        PinQueryAndWeightToL0a(s1L0LoopCnt, s1gL0RealSize, runInfo);
    }

    // 1-to-1 128-token sub-block list (2x finer skip granularity for mode=2!)
    S2BlockDesc blks[16];
    int64_t blkCnt = 0;
    uint32_t actS2 = runInfo.actualSingleProcessSInnerSize;
    uint16_t mask = runInfo.activeSubMask;
    if (mask == 0xFFFFU) {
        for (uint32_t off = 0; off < actS2; off += 128U) {
            uint32_t sz = (off + 128U > actS2) ? (actS2 - off) : 128U;
            blks[blkCnt].gmOff = static_cast<uint16_t>(off);
            blks[blkCnt].realSize = static_cast<uint16_t>(sz);
            blkCnt++;
        }
    } else if (mask != 0U) {
        for (uint32_t sub = 0; sub < 16U; sub++) {
            uint32_t off = sub << 7;
            if (off >= actS2) {
                break;
            }
            if ((static_cast<uint32_t>(mask) >> sub) & 1U) {
                uint32_t sz = (off + 128U > actS2) ? (actS2 - off) : 128U;
                blks[blkCnt].gmOff = static_cast<uint16_t>(off);
                blks[blkCnt].realSize = static_cast<uint16_t>(sz);
                blkCnt++;
            }
        }
    }

    if (blkCnt == 0) {
        if (runInfo.isLastS2InnerLoop) {
            SetFlag<HardEvent::M_MTE1>(L0A_PIN_M_MTE1_EVENT);
        }
        return;
    }

    // Prologue: load K(0) -> keyL1 -> l0bK[0], and prefetch K(1) -> keyL1!
    IssueKeyLoad(keyL1LoadIdx_, blks[0].gmOff, blks[0].realSize, runInfo);
    keyL1LoadIdx_++;
    {
        uint64_t kBuf0 = keyL1BufIdx_ & 1ULL;
        WaitFlag<HardEvent::MTE2_MTE1>(KEY_MTE2_MTE1_EVENT + kBuf0);
        WaitFlag<HardEvent::M_MTE1>(L0BK_M_MTE1_EVENT + 0ULL);
        LoadKeyToL0b(blks[0].realSize, kBuf0, 0ULL);
        SetFlag<HardEvent::MTE1_MTE2>(KEY_MTE1_MTE2_EVENT + kBuf0);
        keyL1BufIdx_++;
        SetFlag<HardEvent::MTE1_M>(L0BK_MTE1_M_EVENT + 0ULL);
    }
    if (blkCnt > 1) {
        IssueKeyLoad(keyL1LoadIdx_, blks[1].gmOff, blks[1].realSize, runInfo);
        keyL1LoadIdx_++;
    }

    uint64_t prevOff = 0;
    uint64_t prevReal = 0;

    // Steady-state loop: 100% 4-pipe overlap of QK(b) + FixpSToL1(b) + LoadKey(b+1) + LoadS(b-1) + WS(b-1) + FixpResToGm(b-1)
    for (int64_t b = 0; b < blkCnt; b++) {
        uint64_t curOff = blks[b].gmOff;
        uint64_t curReal = blks[b].realSize;
        uint64_t curBank = static_cast<uint64_t>(b) & 1ULL;
        uint64_t prevBank = curBank ^ 1ULL;
        uint64_t kSlot = curBank;
        uint64_t nextKSlot = curBank ^ 1ULL;
        uint64_t wsSlot = prevBank; // maps to L0C slot 2 + wsSlot

        WaitFlag<HardEvent::MTE1_M>(L0BK_MTE1_M_EVENT + kSlot);
        if (b > 0) {
            WaitFlag<HardEvent::FIX_M>(L0CWS_FIX_M_EVENT + wsSlot);
        }

        for (uint64_t q = 0; q < s1L0LoopCnt; q++) {
            // 1) PIPE_MTE1: Load S(b-1, q) into l0bS[q & 1] (overlaps ComputeQk(b, q)!)
            if (b > 0 && rowsPerQSlot_ == 1ULL) {
                uint64_t sSlot = q & 1ULL;
                WaitFlag<HardEvent::M_MTE1>(L0BS_M_MTE1_EVENT + sSlot);
                if (q == 0ULL) {
                    WaitFlag<HardEvent::FIX_MTE1>(SL1_FIRST_FIX_MTE1_EVENT + prevBank);
                } else if (q == 1ULL) {
                    WaitFlag<HardEvent::FIX_MTE1>(SL1_REST_FIX_MTE1_EVENT + prevBank);
                }
                LoadSToL0b(prevReal, prevBank * 4ULL + q, 0ULL, 2ULL + sSlot);
                if (q + 1ULL == s1L0LoopCnt) {
                    SetFlag<HardEvent::MTE1_FIX>(SL1_BANK_MTE1_FIX_EVENT + prevBank);
                }
                SetFlag<HardEvent::MTE1_M>(L0BS_MTE1_M_EVENT + sSlot);
            }

            // 2) PIPE_M: ComputeQk(b, q) into cQK[q & 1]
            uint64_t qkCSlot = q & 1ULL;
            WaitFlag<HardEvent::FIX_M>(L0CQK_FIX_M_EVENT + qkCSlot);
            ComputeQk(static_cast<uint64_t>(s1gL0RealSize[q]), curReal, q, kSlot, qkCSlot);
            if (q + 1ULL == s1L0LoopCnt) {
                SetFlag<HardEvent::M_MTE1>(L0BK_M_MTE1_EVENT + kSlot);
            }
            SetFlag<HardEvent::M_FIX>(L0CQK_M_FIX_EVENT + qkCSlot);

            // 3) PIPE_FIX: FixpSToL1(b, q) into sL1[curBank][q]
            WaitFlag<HardEvent::M_FIX>(L0CQK_M_FIX_EVENT + qkCSlot);
            if (q == 0ULL) {
                WaitFlag<HardEvent::MTE1_FIX>(SL1_BANK_MTE1_FIX_EVENT + curBank);
            }
            FixpSToL1(static_cast<uint64_t>(s1gL0RealSize[q]), curReal, qkCSlot, curBank * 4ULL + q);
            SetFlag<HardEvent::FIX_M>(L0CQK_FIX_M_EVENT + qkCSlot);
            if (q == 0ULL) {
                SetFlag<HardEvent::FIX_MTE1>(SL1_FIRST_FIX_MTE1_EVENT + curBank);
            }
            if (s1L0LoopCnt > 1ULL && q + 1ULL == s1L0LoopCnt) {
                SetFlag<HardEvent::FIX_MTE1>(SL1_REST_FIX_MTE1_EVENT + curBank);
            }

            // 4) PIPE_MTE1: Preload K(b+1) into l0bK[nextKSlot], then immediately prefetch K(b+2) on PIPE_MTE2!
            if (q == 0ULL && b + 1 < blkCnt) {
                uint64_t nextKeyBuf = keyL1BufIdx_ & 1ULL;
                WaitFlag<HardEvent::MTE2_MTE1>(KEY_MTE2_MTE1_EVENT + nextKeyBuf);
                WaitFlag<HardEvent::M_MTE1>(L0BK_M_MTE1_EVENT + nextKSlot);
                LoadKeyToL0b(blks[b + 1].realSize, nextKeyBuf, nextKSlot);
                SetFlag<HardEvent::MTE1_MTE2>(KEY_MTE1_MTE2_EVENT + nextKeyBuf);
                keyL1BufIdx_++;
                SetFlag<HardEvent::MTE1_M>(L0BK_MTE1_M_EVENT + nextKSlot);
                if (b + 2 < blkCnt) {
                    IssueKeyLoad(keyL1LoadIdx_, blks[b + 2].gmOff, blks[b + 2].realSize, runInfo);
                    keyL1LoadIdx_++;
                }
            }

            // 5) PIPE_M: ComputeWsRow(b-1, q) into cWS[wsSlot]
            if (b > 0) {
                if (rowsPerQSlot_ == 1ULL) {
                    uint64_t sSlot = q & 1ULL;
                    WaitFlag<HardEvent::MTE1_M>(L0BS_MTE1_M_EVENT + sSlot);
                    ComputeWsRow(prevReal, q, q, 2ULL + sSlot, 2ULL + wsSlot);
                    SetFlag<HardEvent::M_MTE1>(L0BS_M_MTE1_EVENT + sSlot);
                } else {
                    if (q == 0ULL) {
                        WaitFlag<HardEvent::FIX_MTE1>(SL1_FIRST_FIX_MTE1_EVENT + prevBank);
                    } else if (q == 1ULL) {
                        WaitFlag<HardEvent::FIX_MTE1>(SL1_REST_FIX_MTE1_EVENT + prevBank);
                    }
                    uint64_t g = constInfo_.gSize;
                    uint64_t baseRow = q * rowsPerQSlot_;
                    uint64_t sub = 0;
                    for (uint64_t mOff = 0; mOff < static_cast<uint64_t>(s1gL0RealSize[q]); mOff += g) {
                        uint64_t sSlot = sub & 1ULL;
                        WaitFlag<HardEvent::M_MTE1>(L0BS_M_MTE1_EVENT + sSlot);
                        LoadSToL0b(prevReal, prevBank * 4ULL + q, mOff, 2ULL + sSlot);
                        SetFlag<HardEvent::MTE1_M>(L0BS_MTE1_M_EVENT + sSlot);
                        WaitFlag<HardEvent::MTE1_M>(L0BS_MTE1_M_EVENT + sSlot);
                        ComputeWsRow(prevReal, baseRow + sub, baseRow + sub, 2ULL + sSlot, 2ULL + wsSlot);
                        SetFlag<HardEvent::M_MTE1>(L0BS_M_MTE1_EVENT + sSlot);
                        sub++;
                    }
                    if (q + 1ULL == s1L0LoopCnt) {
                        SetFlag<HardEvent::MTE1_FIX>(SL1_BANK_MTE1_FIX_EVENT + prevBank);
                    }
                }
            }
        }

        if (b > 0) {
            SetFlag<HardEvent::M_FIX>(L0CWS_M_FIX_EVENT + wsSlot);
            WaitFlag<HardEvent::M_FIX>(L0CWS_M_FIX_EVENT + wsSlot);
            FixpResToGm(totalRows, prevReal, prevOff, 2ULL + wsSlot, runInfo);
            SetFlag<HardEvent::FIX_M>(L0CWS_FIX_M_EVENT + wsSlot);
        }

        prevOff = curOff;
        prevReal = curReal;
    }

    // Epilogue: drain WS for final block (blkCnt - 1)
    {
        uint64_t lastBank = static_cast<uint64_t>(blkCnt - 1) & 1ULL;
        uint64_t wsSlot = lastBank;
        WaitFlag<HardEvent::FIX_M>(L0CWS_FIX_M_EVENT + wsSlot);
        if (rowsPerQSlot_ == 1ULL) {
            for (uint64_t q = 0; q < s1L0LoopCnt; q++) {
                uint64_t sSlot = q & 1ULL;
                WaitFlag<HardEvent::M_MTE1>(L0BS_M_MTE1_EVENT + sSlot);
                if (q == 0ULL) {
                    WaitFlag<HardEvent::FIX_MTE1>(SL1_FIRST_FIX_MTE1_EVENT + lastBank);
                } else if (q == 1ULL) {
                    WaitFlag<HardEvent::FIX_MTE1>(SL1_REST_FIX_MTE1_EVENT + lastBank);
                }
                LoadSToL0b(prevReal, lastBank * 4ULL + q, 0ULL, 2ULL + sSlot);
                if (q + 1ULL == s1L0LoopCnt) {
                    SetFlag<HardEvent::MTE1_FIX>(SL1_BANK_MTE1_FIX_EVENT + lastBank);
                }
                SetFlag<HardEvent::MTE1_M>(L0BS_MTE1_M_EVENT + sSlot);
                WaitFlag<HardEvent::MTE1_M>(L0BS_MTE1_M_EVENT + sSlot);
                ComputeWsRow(prevReal, q, q, 2ULL + sSlot, 2ULL + wsSlot);
                SetFlag<HardEvent::M_MTE1>(L0BS_M_MTE1_EVENT + sSlot);
            }
        } else {
            uint64_t g = constInfo_.gSize;
            for (uint64_t q = 0; q < s1L0LoopCnt; q++) {
                if (q == 0ULL) {
                    WaitFlag<HardEvent::FIX_MTE1>(SL1_FIRST_FIX_MTE1_EVENT + lastBank);
                } else if (q == 1ULL) {
                    WaitFlag<HardEvent::FIX_MTE1>(SL1_REST_FIX_MTE1_EVENT + lastBank);
                }
                uint64_t baseRow = q * rowsPerQSlot_;
                uint64_t sub = 0;
                for (uint64_t mOff = 0; mOff < static_cast<uint64_t>(s1gL0RealSize[q]); mOff += g) {
                    uint64_t sSlot = sub & 1ULL;
                    WaitFlag<HardEvent::M_MTE1>(L0BS_M_MTE1_EVENT + sSlot);
                    LoadSToL0b(prevReal, lastBank * 4ULL + q, mOff, 2ULL + sSlot);
                    SetFlag<HardEvent::MTE1_M>(L0BS_MTE1_M_EVENT + sSlot);
                    WaitFlag<HardEvent::MTE1_M>(L0BS_MTE1_M_EVENT + sSlot);
                    ComputeWsRow(prevReal, baseRow + sub, baseRow + sub, 2ULL + sSlot, 2ULL + wsSlot);
                    SetFlag<HardEvent::M_MTE1>(L0BS_M_MTE1_EVENT + sSlot);
                    sub++;
                }
                if (q + 1ULL == s1L0LoopCnt) {
                    SetFlag<HardEvent::MTE1_FIX>(SL1_BANK_MTE1_FIX_EVENT + lastBank);
                }
            }
        }
        SetFlag<HardEvent::M_FIX>(L0CWS_M_FIX_EVENT + wsSlot);
        WaitFlag<HardEvent::M_FIX>(L0CWS_M_FIX_EVENT + wsSlot);
        FixpResToGm(totalRows, prevReal, prevOff, 2ULL + wsSlot, runInfo);
        SetFlag<HardEvent::FIX_M>(L0CWS_FIX_M_EVENT + wsSlot);
    }

    if (runInfo.isLastS2InnerLoop) {
        SetFlag<HardEvent::M_MTE1>(L0A_PIN_M_MTE1_EVENT);
    }
}

template <typename QLIV2T>
__aicore__ inline void QLIV2Matmul<QLIV2T>::KeyNd2NzForPA(uint64_t bufSlot, uint64_t s2L1RealSize, uint64_t s2GmOffset,
                                                          const QLIV2Common::RunInfo &runInfo)
{
    uint64_t blkStride = constInfo_.keyStride0 != 0 ?
                             static_cast<uint64_t>(constInfo_.keyStride0) :
                             static_cast<uint64_t>(constInfo_.kCacheBlockSize) * constInfo_.kHeadNum *
                                 constInfo_.headDim;
    uint64_t s2Align16 = (s2L1RealSize + 15ULL) & ~15ULL;

    if (constInfo_.kCacheBlockSize == 128U && (s2GmOffset & 127ULL) == 0ULL) {
        uint64_t s2BlkId0 = s2GmOffset >> 7;
        uint64_t batchOff = static_cast<uint64_t>(runInfo.bIdx) * constInfo_.maxBlockNumPerBatch;
        uint64_t keyOff0 = static_cast<uint64_t>(blkTableGm_.GetValue(batchOff + s2BlkId0)) * blkStride;
        Nd2NzParams nd2nzPara;
        nd2nzPara.ndNum = 1;
        nd2nzPara.nValue = s2L1RealSize;
        nd2nzPara.dValue = constInfo_.headDim;
        nd2nzPara.srcDValue = constInfo_.headDim;
        nd2nzPara.dstNzC0Stride = s2Align16;
        nd2nzPara.dstNzNStride = 1;
        nd2nzPara.srcNdMatrixStride = 0;
        nd2nzPara.dstNzMatrixStride = 0;
        DataCopy(keyL1_[bufSlot * KEY_BUFFER_OFFSET], keyGm_[keyOff0], nd2nzPara);
        return;
    }

    uint64_t s2L1Offset = 0;
    while (s2L1Offset < s2L1RealSize) {
        uint64_t s2BlkId = (s2L1Offset + s2GmOffset) / constInfo_.kCacheBlockSize;
        uint64_t s2BlkOffset = (s2L1Offset + s2GmOffset) % constInfo_.kCacheBlockSize;
        uint64_t keyGmOffset = static_cast<uint64_t>(
                                   blkTableGm_.GetValue(runInfo.bIdx * constInfo_.maxBlockNumPerBatch + s2BlkId)) *
                                   blkStride +
                               s2BlkOffset * constInfo_.headDim;
        uint64_t s2Mte2Size = s2L1RealSize - s2L1Offset;
        s2Mte2Size = s2BlkOffset + s2Mte2Size >= constInfo_.kCacheBlockSize ? constInfo_.kCacheBlockSize - s2BlkOffset :
                                                                              s2Mte2Size;
        Nd2NzParams nd2nzPara;
        nd2nzPara.ndNum = 1;
        nd2nzPara.nValue = s2Mte2Size;
        nd2nzPara.dValue = constInfo_.headDim;
        nd2nzPara.srcDValue = constInfo_.headDim;
        nd2nzPara.dstNzC0Stride = s2Align16;
        nd2nzPara.dstNzNStride = 1;
        nd2nzPara.srcNdMatrixStride = 0;
        nd2nzPara.dstNzMatrixStride = 0;
        DataCopy(keyL1_[bufSlot * KEY_BUFFER_OFFSET + s2L1Offset * S8_BLOCK_CUBE], keyGm_[keyGmOffset], nd2nzPara);
        s2L1Offset += s2Mte2Size;
    }
}

template <typename QLIV2T>
__aicore__ inline void QLIV2Matmul<QLIV2T>::KeyNd2Nz(uint64_t bufSlot, uint64_t s2L1RealSize, uint64_t s2GmOffset,
                                                     const QLIV2Common::RunInfo &runInfo)
{
    uint64_t dStride = constInfo_.headDim;
    if constexpr (K_LAYOUT_T == LI_LAYOUT::BSND || K_LAYOUT_T == LI_LAYOUT::TND) {
        dStride = constInfo_.headDim * constInfo_.kHeadNum;
    }
    Nd2NzParams nd2nzPara;
    nd2nzPara.ndNum = 1;
    nd2nzPara.nValue = s2L1RealSize;
    nd2nzPara.dValue = constInfo_.headDim;
    nd2nzPara.srcDValue = dStride;
    nd2nzPara.dstNzC0Stride = (s2L1RealSize + 15ULL) & ~15ULL;
    nd2nzPara.dstNzNStride = 1;
    nd2nzPara.srcNdMatrixStride = 0;
    nd2nzPara.dstNzMatrixStride = 0;
    DataCopy(keyL1_[bufSlot * KEY_BUFFER_OFFSET],
             keyGm_[runInfo.tensorKeyOffset + s2GmOffset * constInfo_.headDim], nd2nzPara);
}

template <typename QLIV2T>
__aicore__ inline void QLIV2Matmul<QLIV2T>::WeightDmaCopy(uint64_t s1gL1RealSize, const QLIV2Common::RunInfo &runInfo)
{
    DataCopyParams copyInParams;
    copyInParams.blockCount = 1;
    copyInParams.blockLen = s1gL1RealSize;
    copyInParams.srcStride = 0;
    copyInParams.dstStride = 0;
    DataCopy(weightL1_[(qwL1Mte2BufIdx_ & 1ULL) * WEIGHT_BUFFER_OFFSET],
             weightGm_[(runInfo.loop & 1U) * BLOCK_CUBE * constInfo_.mBaseSize], copyInParams);
}

template <typename QLIV2T>
__aicore__ inline void QLIV2Matmul<QLIV2T>::QueryNd2Nz(uint64_t s1gL1RealSize, const QLIV2Common::RunInfo &runInfo)
{
    Nd2NzParams nd2nzPara;
    nd2nzPara.ndNum = 1;
    nd2nzPara.nValue = s1gL1RealSize;
    nd2nzPara.dValue = constInfo_.headDim;
    nd2nzPara.srcDValue = constInfo_.headDim;
    nd2nzPara.dstNzC0Stride = (s1gL1RealSize + 15ULL) & ~15ULL;
    nd2nzPara.dstNzNStride = 1;
    nd2nzPara.srcNdMatrixStride = 0;
    nd2nzPara.dstNzMatrixStride = 0;
    DataCopy(queryL1_[(qwL1Mte2BufIdx_ & 1ULL) * QUERY_BUFFER_OFFSET], queryGm_[runInfo.tensorQueryOffset],
             nd2nzPara);
}

template <typename QLIV2T>
__aicore__ inline void QLIV2Matmul<QLIV2T>::AllocEventID()
{
    SetFlag<HardEvent::MTE1_MTE2>(KEY_MTE1_MTE2_EVENT + 0);
    SetFlag<HardEvent::MTE1_MTE2>(KEY_MTE1_MTE2_EVENT + 1);
    SetFlag<HardEvent::MTE1_MTE2>(QW_MTE1_MTE2_EVENT + 0);
    SetFlag<HardEvent::MTE1_MTE2>(QW_MTE1_MTE2_EVENT + 1);

    SetFlag<HardEvent::M_MTE1>(L0A_PIN_M_MTE1_EVENT);
    SetFlag<HardEvent::M_MTE1>(L0BK_M_MTE1_EVENT + 0);
    SetFlag<HardEvent::M_MTE1>(L0BK_M_MTE1_EVENT + 1);
    SetFlag<HardEvent::M_MTE1>(L0BS_M_MTE1_EVENT + 0);
    SetFlag<HardEvent::M_MTE1>(L0BS_M_MTE1_EVENT + 1);

    SetFlag<HardEvent::FIX_M>(L0CQK_FIX_M_EVENT + 0);
    SetFlag<HardEvent::FIX_M>(L0CQK_FIX_M_EVENT + 1);
    SetFlag<HardEvent::FIX_M>(L0CWS_FIX_M_EVENT + 0);
    SetFlag<HardEvent::FIX_M>(L0CWS_FIX_M_EVENT + 1);

    SetFlag<HardEvent::MTE1_FIX>(SL1_BANK_MTE1_FIX_EVENT + 0);
    SetFlag<HardEvent::MTE1_FIX>(SL1_BANK_MTE1_FIX_EVENT + 1);
}

template <typename QLIV2T>
__aicore__ inline void QLIV2Matmul<QLIV2T>::FreeEventID()
{
    WaitFlag<HardEvent::MTE1_MTE2>(KEY_MTE1_MTE2_EVENT + 0);
    WaitFlag<HardEvent::MTE1_MTE2>(KEY_MTE1_MTE2_EVENT + 1);
    WaitFlag<HardEvent::MTE1_MTE2>(QW_MTE1_MTE2_EVENT + 0);
    WaitFlag<HardEvent::MTE1_MTE2>(QW_MTE1_MTE2_EVENT + 1);

    WaitFlag<HardEvent::M_MTE1>(L0A_PIN_M_MTE1_EVENT);
    WaitFlag<HardEvent::M_MTE1>(L0BK_M_MTE1_EVENT + 0);
    WaitFlag<HardEvent::M_MTE1>(L0BK_M_MTE1_EVENT + 1);
    WaitFlag<HardEvent::M_MTE1>(L0BS_M_MTE1_EVENT + 0);
    WaitFlag<HardEvent::M_MTE1>(L0BS_M_MTE1_EVENT + 1);

    WaitFlag<HardEvent::FIX_M>(L0CQK_FIX_M_EVENT + 0);
    WaitFlag<HardEvent::FIX_M>(L0CQK_FIX_M_EVENT + 1);
    WaitFlag<HardEvent::FIX_M>(L0CWS_FIX_M_EVENT + 0);
    WaitFlag<HardEvent::FIX_M>(L0CWS_FIX_M_EVENT + 1);

    WaitFlag<HardEvent::MTE1_FIX>(SL1_BANK_MTE1_FIX_EVENT + 0);
    WaitFlag<HardEvent::MTE1_FIX>(SL1_BANK_MTE1_FIX_EVENT + 1);
}
} // namespace QLIV2Kernel
#endif // QUANT_LIGHTNING_INDEXER_V2_SERVICE_CUBE_H
