package auth

import (
	"context"
	"errors"
	"net/url"
	"os/exec"
	"runtime"
	"strings"
)

// openBrowser öffnet eine HTTP/HTTPS-URL im Standardbrowser des Systems.
func openBrowser(targetURL string) error {
	u, err := url.Parse(strings.TrimSpace(targetURL))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return errors.New("auth: ungültige Browser-URL")
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.CommandContext(context.Background(), "open", u.String())
	case "windows":
		cmd = exec.CommandContext(context.Background(), "rundll32", "url.dll,FileProtocolHandler", u.String())
	default:
		cmd = exec.CommandContext(context.Background(), "xdg-open", u.String())
	}
	return cmd.Start()
}
