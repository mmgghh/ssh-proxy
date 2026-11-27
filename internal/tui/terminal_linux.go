//go:build linux

package tui

import (
	"context"
	"fmt"
	"os"
	"syscall"
	"time"
	"unicode/utf8"
	"unsafe"
)

const (
	keyEscape rune = 27
	keyUp     rune = -1 - iota
	keyDown
	keyLeft
	keyRight
	keyPageUp
	keyPageDown
	keyHome
	keyEnd
	keyDelete
	keyBackTab
	keyPasteStart
	keyPasteEnd
)

func ioctl(file *os.File, cmd uintptr, value unsafe.Pointer) error {
	_, _, err := syscall.Syscall(syscall.SYS_IOCTL, file.Fd(), cmd, uintptr(value))
	if err != 0 {
		return err
	}
	return nil
}

func enterRaw(input, output *os.File) (func() error, error) {
	var previous syscall.Termios
	if err := ioctl(input, syscall.TCGETS, unsafe.Pointer(&previous)); err != nil {
		return nil, fmt.Errorf("dashboard requires terminal input: %w", err)
	}
	var settings syscall.Termios
	if err := ioctl(output, syscall.TCGETS, unsafe.Pointer(&settings)); err != nil {
		return nil, fmt.Errorf("dashboard requires terminal output: %w", err)
	}
	raw := previous
	raw.Iflag &^= syscall.BRKINT | syscall.ICRNL | syscall.INPCK | syscall.ISTRIP | syscall.IXON | syscall.INLCR | syscall.IGNCR | syscall.PARMRK
	raw.Oflag &^= syscall.OPOST
	raw.Cflag &^= syscall.CSIZE | syscall.PARENB
	raw.Cflag |= syscall.CS8
	raw.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.IEXTEN | syscall.ISIG
	// A timer gives the reader a chance to observe cancellation on an idle TTY.
	raw.Cc[syscall.VMIN], raw.Cc[syscall.VTIME] = 0, 1
	if err := ioctl(input, syscall.TCSETS, unsafe.Pointer(&raw)); err != nil {
		return nil, err
	}
	return func() error { return ioctl(input, syscall.TCSETS, unsafe.Pointer(&previous)) }, nil
}

func terminalSize(output *os.File) (cols, rows int) {
	var size [4]uint16
	if ioctl(output, syscall.TIOCGWINSZ, unsafe.Pointer(&size)) != nil || size[0] == 0 || size[1] == 0 {
		return 80, 24
	}
	return int(size[1]), int(size[0])
}

func readKeys(ctx context.Context, input *os.File, keys chan<- rune) error {
	fd := int(input.Fd())
	var chunk [256]byte
	var pending []byte
	for ctx.Err() == nil {
		n, err := syscall.Read(fd, chunk[:])
		switch err {
		case syscall.EINTR:
			continue
		case syscall.EAGAIN:
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(25 * time.Millisecond):
			}
			n = 0
		case nil:
		default:
			return err
		}
		if n > 0 {
			pending = append(pending, chunk[:n]...)
		}
		for len(pending) > 0 {
			key, used := decodeKey(pending, n == 0)
			if used == 0 {
				break
			}
			pending = pending[used:]
			if key == 0 {
				continue
			}
			select {
			case keys <- key:
			case <-ctx.Done():
				return nil
			}
		}
	}
	return nil
}

func decodeKey(input []byte, timeout bool) (rune, int) {
	if input[0] != 27 {
		if !utf8.FullRune(input) && !timeout {
			return 0, 0
		}
		return utf8.DecodeRune(input)
	}
	if len(input) == 1 {
		if timeout {
			return keyEscape, 1
		}
		return 0, 0
	}
	if input[1] != '[' && input[1] != 'O' {
		return 0, 2
	}
	for i := 2; i < len(input); i++ {
		if input[i] < '@' || input[i] > '~' {
			continue
		}
		var key rune
		switch string(input[2 : i+1]) {
		case "A":
			key = keyUp
		case "B":
			key = keyDown
		case "C":
			key = keyRight
		case "D":
			key = keyLeft
		case "H", "1~", "7~":
			key = keyHome
		case "F", "4~", "8~":
			key = keyEnd
		case "3~":
			key = keyDelete
		case "5~":
			key = keyPageUp
		case "6~":
			key = keyPageDown
		case "Z":
			key = keyBackTab
		case "200~":
			key = keyPasteStart
		case "201~":
			key = keyPasteEnd
		}
		return key, i + 1
	}
	if timeout || len(input) >= 64 {
		return 0, len(input)
	}
	return 0, 0
}
