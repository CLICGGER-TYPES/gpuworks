//go:build !unix

package app

import "os"

type clusterBackupOwner struct{}

func clusterBackupTargetOwner(string, string) (clusterBackupOwner, error) {
	return clusterBackupOwner{}, nil
}

func (clusterBackupOwner) applyToDir(string) error    { return nil }
func (clusterBackupOwner) applyToFile(*os.File) error { return nil }
