package runner

func readConfigInput(path string) ([]byte, error) {
	return readWindowsPrivateInput(path, maxConfig)
}

func readSecretInput(path string, maximum int) ([]byte, error) {
	return readWindowsPrivateInput(path, maximum+2)
}
