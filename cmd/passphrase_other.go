//go:build !linux && !darwin

package cmd

import (
	"bufio"
	"os"
	"strings"
)

// readPasswordNoEcho falls back to a plain read where termios is not
// available; CERAA_BACKUP_PASSPHRASE remains the scripted route.
func readPasswordNoEcho(f *os.File) (string, error) {
	line, err := bufio.NewReader(f).ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}
