package runner

import "path/filepath"

func loreEnvironment(home, ca string) []string {
	env := []string{"HOME=" + home, "USERPROFILE=" + home, "APPDATA=" + filepath.Join(home, "appdata"),
		"LOCALAPPDATA=" + filepath.Join(home, "localappdata"), "TEMP=" + home, "TMP=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, "config"), "XDG_DATA_HOME=" + filepath.Join(home, "data"),
		"XDG_CACHE_HOME=" + filepath.Join(home, "cache"), "XDG_STATE_HOME=" + filepath.Join(home, "state"),
		"LORE_FRAGMENT_BUDGET_MIB=64"}
	// Go supplies SystemRoot for Windows exec if this explicit list omits
	// it. Do not read or inherit the supervisor's other environment variables.
	if ca != "" {
		env = append(env, "SSL_CERT_FILE="+ca)
	}
	return env
}
