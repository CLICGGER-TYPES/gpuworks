//go:build !linux

package cluster

type cgroupCPUReader struct{}

func newCgroupCPUReader() *cgroupCPUReader { return &cgroupCPUReader{} }

func (*cgroupCPUReader) read() cpuStallSample { return cpuStallSample{} }
