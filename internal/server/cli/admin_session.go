package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/expose"
)

func (o Options) adminSession(ctx context.Context, args []string, stdout io.Writer) error {
	cfg := app.DefaultConfig()
	fs := flag.NewFlagSet("admin-session", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var username, dataDir string
	fs.StringVar(&username, "user", cfg.AdminUser, "platform administrator username")
	fs.StringVar(&dataDir, "data", "", "data directory (default: data_dir of server.yaml next to the binary, then of the default installation, then ./data)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("admin-session takes no positional arguments: %s", strings.Join(fs.Args(), " "))
	}
	dir, _ := expose.ResolveDataDir(dataDir)
	actor := strings.TrimSpace(os.Getenv("SUDO_USER"))
	if actor == "" {
		actor = "root"
	}
	result, err := app.RequestLocalAdminSession(ctx, dir, username, actor)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "user: %s\n", result.User)
	fmt.Fprintf(stdout, "cookie: %s=%s\n", result.CookieName, result.Token)
	fmt.Fprintf(stdout, "expires_at: %s\n", result.ExpiresAt.UTC().Format(time.RFC3339))
	return nil
}
