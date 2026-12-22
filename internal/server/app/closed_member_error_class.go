//go:build linux && dqlite

package app

import "gpuworks.ai/gpuworks/internal/server/materials/materialmodel"

func closedMemberErrorClass(err error) string {
	return materialmodel.ClosedMemberErrorClass(err)
}
