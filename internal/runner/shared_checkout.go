package runner

import (
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"regexp"
	"strings"
)

type sharedCheckout struct {
	serverAssignment
	Path  string `json:"repository_path"`
	Token string `json:"lore_token"`
}

var nativePathComponent = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func sharedNativeOrigin(raw string) bool {
	if origin(raw, "lores", false) {
		return true
	}
	if !origin(raw, "lore", false) {
		return false
	}
	u, _ := url.Parse(raw)
	return net.ParseIP(u.Hostname()).IsLoopback()
}

func sharedCheckoutConfig(c Config, j job, a sharedCheckout) (Config, error) {
	if !c.sharedJobs() || !validJobRepository(c, j) ||
		a.ID != j.ID || a.Lease != j.Lease || a.RepositoryID != j.RepositoryID ||
		a.NativeID != j.NativeID || a.Branch != j.Branch || a.Revision != j.Revision || a.OutputCapability != "" ||
		!sharedNativeOrigin(c.LoreURL) || !origin(c.authURL(), "https", false) {
		return Config{}, errors.New("checkout does not match the assigned job pin")
	}
	parts := strings.Split(a.Path, "/")
	if len(parts) > 2 || len(a.Path) > 512 {
		return Config{}, errors.New("invalid native checkout path")
	}
	for _, component := range parts {
		if !nativePathComponent.MatchString(component) {
			return Config{}, errors.New("invalid native checkout path")
		}
	}
	if len(a.Token) < 32 || len(a.Token) > 3072 || strings.IndexFunc(a.Token, func(r rune) bool { return r < 33 || r > 126 }) >= 0 {
		return Config{}, errors.New("invalid native checkout credential")
	}
	c.LoreURL = strings.TrimRight(c.LoreURL, "/") + "/" + a.Path
	c.LoreRepositoryID = a.NativeID
	return c, nil
}

func (s *service) checkOutJob(ctx context.Context, j job, scratch string) (string, error) {
	if !s.c.sharedJobs() {
		return checkOut(ctx, s.c, j, scratch)
	}
	// Verify the credential filesystem before obtaining the token; neither the
	// JSON response nor its contents ever enters the durable receipt.
	if err := validateCredentialRoot(s.c.CheckoutCredentialDirectory); err != nil {
		return "", err
	}
	home, err := os.MkdirTemp(s.c.CheckoutCredentialDirectory, "checkout-")
	if err != nil {
		return "", errors.New("could not create native credential workspace")
	}
	defer os.RemoveAll(home)
	if err := validateCredentialRoot(home); err != nil {
		return "", err
	}
	var a sharedCheckout
	if err := s.callJobAPI(ctx, "checkout", j.ID, j.Lease, "", &a); err != nil {
		return "", err
	}
	c, err := sharedCheckoutConfig(s.c, j, a)
	if err != nil {
		return "", err
	}
	return checkOutWithHome(ctx, c, j, scratch, home, home, a.Token)
}
