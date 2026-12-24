package gpu

import (
	"reflect"
	"syscall"
)

// Rdev is int32 on Darwin and uint64 on Linux. Keep the fixture's device
// number encoding while using the native type expected by FileInfo.Sys.
func fakeDeviceStat(rdev uint64) *syscall.Stat_t {
	st := &syscall.Stat_t{}
	field := reflect.ValueOf(&st.Rdev).Elem()
	field.Set(reflect.ValueOf(rdev).Convert(field.Type()))
	return st
}
