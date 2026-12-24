package main

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"io"
	"os"

	"gpuworks.ai/gpuworks/internal/server/distribution/officialspec"
)

func officialSpecCommand(args []string, out io.Writer) error {
	var req officialspec.Request
	flags := flag.NewFlagSet("official-spec", flag.ContinueOnError)
	dir := flags.String("dir", "", "local channel mirror")
	flags.StringVar(&req.Channel, "channel", "", "release or nightly")
	flags.StringVar(&req.ChannelVersion, "channel-version", "", "signed template catalog version")
	flags.StringVar(&req.Model, "model", "", "original model ID")
	flags.StringVar(&req.Spec, "spec", "", "exact spec name")
	flags.StringVar(&req.Hub, "hub", "", "expected market ID")
	flags.StringVar(&req.ReleaseID, "release-id", "", "approved release ID")
	flags.StringVar(&req.Version, "version", "", "approved market version")
	manifest := flags.String("manifest", "", "exact unsigned platform payload")
	id := flags.String("key-id", "", "dedicated official proof key ID")
	keyPath := flags.String("key-file", "", "owner-only PKCS8 Ed25519 PEM file")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *dir == "" || *manifest == "" || *id == "" || *keyPath == "" {
		return errors.New("mirror, manifest and dedicated proof key required")
	}
	payload, err := readSpecInput(*manifest, 1<<20, false)
	if err != nil {
		return err
	}
	private, err := readSpecInput(*keyPath, 4096, true)
	if err != nil {
		return err
	}
	block, tail := pem.Decode(private)
	if block == nil || block.Type != "PRIVATE KEY" || len(tail) != 0 {
		return errors.New("expected a single PKCS8 PEM key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	key, ok := parsed.(ed25519.PrivateKey)
	if err != nil || !ok {
		return errors.New("expected an Ed25519 private key")
	}
	root, err := os.OpenRoot(*dir)
	if err != nil {
		return err
	}
	defer root.Close()
	proof, err := officialspec.Sign(root.FS(), req, payload, *id, key)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(proof)
}

func readSpecInput(path string, max int64, private bool) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !stat.Mode().IsRegular() || private && stat.Mode().Perm()&0077 != 0 {
		return nil, errors.New("expected regular input files and owner-only key permissions")
	}
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, errors.New("signing input too large")
	}
	return data, nil
}
