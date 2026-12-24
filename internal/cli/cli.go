// Package cli holds what the commands of kula and kula-hub share.
package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"strings"
	"syscall"

	"github.com/charmbracelet/x/term"
)

// SeedConfig prepares a config path given with -config, which the program then
// must read: one that does not exist is created from example, the packaged
// one, as on a first run. When that fails, it is an error — never a
// start on built-in defaults, which would serve with auth off. The file is
// created exclusively, so a link left at the path is not followed.
func SeedConfig(path string, example []byte) error {
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		return nil // exists, or cannot be looked at: loading reports it
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("config %q does not exist and cannot be created from the packaged example: %w", path, err)
	}
	if _, err = f.Write(example); err == nil {
		err = f.Close()
	} else {
		_ = f.Close()
	}
	if err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("config %q does not exist and cannot be created from the packaged example: %w", path, err)
	}
	log.Printf("Warning: config %q did not exist; seeded it from the packaged example", path)
	return nil
}

// ReadPassword reads a password for hash-password: typed at a terminal, which
// shows an asterisk for each byte, or as one line of standard input.
func ReadPassword() string {
	fmt.Print("Enter password: ")
	fd := uintptr(syscall.Stdin)
	oldState, err := term.MakeRaw(fd)
	if err != nil {
		// Not a terminal: read one line. Only its line ending is dropped, so
		// the hash is of exactly the password a login will send.
		reader := bufio.NewReader(os.Stdin)
		password, _ := reader.ReadString('\n')
		return strings.TrimRight(password, "\r\n")
	}
	defer func() { _ = term.Restore(fd, oldState) }()

	var password []byte
	b := make([]byte, 1)
	for {
		n, err := os.Stdin.Read(b)
		if err != nil || n == 0 {
			break
		}

		if b[0] == '\n' || b[0] == '\r' {
			fmt.Print("\n\r")
			break
		}

		if b[0] == 3 { // Ctrl+C
			_ = term.Restore(fd, oldState)
			os.Exit(1)
		}

		if b[0] == 127 || b[0] == '\b' { // Backspace
			if len(password) > 0 {
				password = password[:len(password)-1]
				fmt.Print("\b \b")
			}
			continue
		}

		password = append(password, b[0])
		fmt.Print("*")
	}
	return string(password)
}
