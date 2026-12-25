//go:build linux && dqlite

package cluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/canonical/go-dqlite/v3/client"
	"gopkg.in/yaml.v3"
)

// migrateSingleDatabaseAddress moves an existing loopback single-member
// database off an ephemeral port before the database process starts. It
// verifies persisted Raft membership on a private Unix socket (never binding
// the old TCP port), reserves a port outside the ephemeral range on the same
// loopback host, updates both Raft's persisted membership and the directory's
// YAML identity files, and keeps the new port reserved until the caller
// releases it once the database process listens.
func migrateSingleDatabaseAddress(ctx context.Context, dir string, id uint64, oldAddress string) (string, func(), error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	host, _, err := net.SplitHostPort(oldAddress)
	if err != nil {
		return "", nil, fmt.Errorf("parse database address %q: %w", oldAddress, err)
	}
	newAddress, release, err := reserveDatabaseAddressForHost(host)
	if err != nil {
		return "", nil, err
	}
	abort := func(err error) (string, func(), error) {
		release()
		return "", nil, err
	}
	if err := verifyIsolatedSingleVoter(ctx, dir, id, oldAddress); err != nil {
		return abort(err)
	}
	updated := client.NodeInfo{ID: id, Address: newAddress, Role: client.Voter}
	if err := retryHelperLockBusy(ctx, func() error {
		return reconfigureSingleVoter(ctx, dir, updated)
	}); err != nil {
		return abort(fmt.Errorf("reconfigure single-member database port: %w", err))
	}
	if err := writeSingleMemberIdentityFiles(dir, id, newAddress); err != nil {
		return abort(fmt.Errorf("persist migrated database address: %w", err))
	}
	slog.Info("migrated single-member database out of ephemeral port range",
		"member_id", id,
		"from", oldAddress,
		"to", newAddress,
	)
	return newAddress, release, nil
}

// verifyIsolatedSingleVoter opens the Raft directory on an isolated abstract
// Unix socket (without binding its TCP port or dialing peers) and confirms
// that persisted Raft membership really is this single loopback voter before
// reconfigure overwrites the Raft configuration.
func verifyIsolatedSingleVoter(ctx context.Context, dir string, id uint64, address string) (resultErr error) {
	var socket string
	var closeNode func() error
	err := retryHelperLockBusy(ctx, func() error {
		var openErr error
		socket, closeNode, openErr = openIsolatedNode(ctx, id, address, dir, "@", "single-member port migration rejects outbound Raft")
		return openErr
	})
	if err != nil {
		return fmt.Errorf("verify single-member Raft membership before port migration: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, closeNode()) }()
	if !strings.HasPrefix(socket, "@") || len(socket) < 2 {
		return errors.New("isolated database node did not bind a private Unix socket")
	}
	dial := func(dialCtx context.Context, requested string) (net.Conn, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if requested != address {
			return nil, fmt.Errorf("isolated single-member check rejects unexpected address %q", requested)
		}
		return (&net.Dialer{}).DialContext(dialCtx, "unix", socket)
	}
	c, err := client.New(ctx, address, client.WithDialFunc(dial))
	if err != nil {
		return fmt.Errorf("connect to isolated single-member database: %w", err)
	}
	members, err := c.Cluster(ctx)
	closeClientErr := c.Close()
	if err != nil {
		return fmt.Errorf("read single-member Raft membership: %w", errors.Join(err, closeClientErr))
	}
	if closeClientErr != nil {
		return fmt.Errorf("close isolated single-member client: %w", closeClientErr)
	}
	if len(members) == 0 {
		return errors.New("database Raft configuration has no members")
	}
	if len(members) != 1 {
		return errors.New("database has multiple members; use explicit cluster startup")
	}
	if members[0].ID != id || members[0].Role != client.Voter || !isLoopbackAddress(members[0].Address) {
		return fmt.Errorf("database Raft configuration is not loopback voter %d: %+v", id, members[0])
	}
	return nil
}

// writeSingleMemberIdentityFiles stages and syncs both YAML files before
// renaming either into place. cluster.yaml is renamed first and info.yaml
// second so that a crash between the two renames leaves info.yaml on the old
// ephemeral loopback address and triggers recovery on the next restart.
func writeSingleMemberIdentityFiles(dir string, id uint64, address string) error {
	info := singleNodeInfo{ID: id, Address: address, Role: 0}
	infoBytes, err := yaml.Marshal(info)
	if err != nil {
		return err
	}
	clusterBytes, err := yaml.Marshal([]singleNodeInfo{info})
	if err != nil {
		return err
	}
	clusterTmp, err := stageSingleMemberFile(dir, ".cluster.yaml.tmp-*", clusterBytes)
	if err != nil {
		return err
	}
	defer func() {
		if clusterTmp != "" {
			_ = os.Remove(clusterTmp)
		}
	}()
	infoTmp, err := stageSingleMemberFile(dir, ".info.yaml.tmp-*", infoBytes)
	if err != nil {
		return err
	}
	defer func() {
		if infoTmp != "" {
			_ = os.Remove(infoTmp)
		}
	}()
	if err := os.Rename(clusterTmp, filepath.Join(dir, "cluster.yaml")); err != nil {
		return err
	}
	clusterTmp = ""
	if err := os.Rename(infoTmp, filepath.Join(dir, "info.yaml")); err != nil {
		return err
	}
	infoTmp = ""
	return syncConversionDirectory(dir)
}

func stageSingleMemberFile(dir, pattern string, content []byte) (string, error) {
	file, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	path := file.Name()
	cleanup := func(err error) (string, error) {
		_ = file.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := file.Chmod(0o600); err != nil {
		return cleanup(err)
	}
	if _, err := file.Write(content); err != nil {
		return cleanup(err)
	}
	if err := file.Sync(); err != nil {
		return cleanup(err)
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}
