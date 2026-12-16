//go:build !windows

package runner

import "path/filepath"

func loreEnvironment(home, ca string) []string {
	env := []string{"PATH=/usr/bin:/bin", "HOME=" + home, "TMPDIR=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, "config"), "XDG_DATA_HOME=" + filepath.Join(home, "data"),
		"XDG_CACHE_HOME=" + filepath.Join(home, "cache"), "XDG_STATE_HOME=" + filepath.Join(home, "state"),
		"LORE_FRAGMENT_BUDGET_MIB=64"}
	if ca != "" {
		env = append(env, "SSL_CERT_FILE="+ca)
	}
	return env
}
