package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
)

// Resolve a current copy through the same management endpoints as the UI.
// The CLI has no database or package-store access and never re-encodes YAML.
func communityCommand(ctx context.Context, args []string, stderr io.Writer) error {
	if len(args) == 0 || args[0] != "export" {
		return errors.New("expected community export")
	}
	flags := flag.NewFlagSet("community export", flag.ContinueOnError)
	flags.SetOutput(stderr)
	server := flags.String("server", "", "HTTPS cluster origin or loopback HTTP origin")
	id := flags.String("copy-id", "", "market copy ID")
	tokenFile := flags.String("token-file", "", "file containing a management bearer token")
	output := flags.String("out", "", "new output file for the signed original")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 || *id == "" || *output == "" || *tokenFile == "" {
		return errors.New("expected --server, --copy-id, --token-file and --out")
	}
	u, err := url.Parse(*server)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Trim(u.Path, "/") != "" ||
		(u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()))) {
		return errors.New("expected an HTTPS origin or HTTP on loopback")
	}
	secret, err := os.ReadFile(*tokenFile)
	if err != nil {
		return err
	}
	token := strings.TrimSpace(string(secret))
	if token == "" || strings.ContainsAny(token, " \r\n\t") {
		return errors.New("expected one bearer token")
	}
	client := http.Client{Timeout: 45 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(route string) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.Scheme+"://"+u.Host+"/api/v1/"+route, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept-Encoding", "identity")
		res, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("cluster returned HTTP %d", res.StatusCode)
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, dto.CommunityMaxArtifactBytes+1))
		if err != nil {
			return nil, err
		}
		if len(data) > dto.CommunityMaxArtifactBytes {
			return nil, errors.New("response too large")
		}
		return data, nil
	}
	raw, err := get("community/copies")
	if err != nil {
		return err
	}
	var copies dto.List[dto.CommunityCopy]
	if err = json.Unmarshal(raw, &copies); err != nil {
		return err
	}
	for _, copy := range copies.Items {
		if copy.CopyID != *id {
			continue
		}
		q := url.Values{"model_id": {copy.ModelKey}, "spec_source": {"community"}, "spec_name": {copy.LocalSpecName}}
		data, err := get("inference-templates/export?" + q.Encode())
		if err != nil {
			return err
		}
		if len(data) == 0 || fmt.Sprintf("sha256:%x", sha256.Sum256(data)) != copy.FileSHA {
			return errors.New("original changed or digest mismatch")
		}
		f, err := os.OpenFile(*output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, err = f.Write(data)
		if err = errors.Join(err, f.Close()); err != nil {
			_ = os.Remove(*output)
			return err
		}
		return nil
	}
	return errors.New("current copy not found")
}
