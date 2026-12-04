//go:build !linux

package tmuxserver

func serverBinary(string) string {
	return ""
}

func serverBinaryFromEnv(string, string) string {
	return ""
}
