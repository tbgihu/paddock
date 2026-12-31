package main

import (
	"bufio"
	"fmt"
	"os"
	"strings"
	"syscall"
	"unsafe"
)

func termWidth() int {
	var ws struct{ Row, Col, X, Y uint16 }
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, os.Stdout.Fd(), uintptr(syscall.TIOCGWINSZ), uintptr(unsafe.Pointer(&ws)))
	if e != 0 || ws.Col == 0 {
		return 100
	}
	return int(ws.Col)
}

// ask puts a yes/no question to the person at the terminal (also when the program's
// input is a pipe, as with curl | bash), with a default for Enter.
func ask(question string, def bool) bool {
	tty, err := os.Open("/dev/tty")
	if err != nil {
		return def
	}
	defer tty.Close()
	hint := "y/N"
	if def {
		hint = "Y/n"
	}
	for {
		fmt.Printf("%s [%s] ", question, hint)
		line, err := bufio.NewReader(tty).ReadString('\n')
		if err != nil {
			return def
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "":
			return def
		case "y", "yes":
			return true
		case "n", "no":
			return false
		}
	}
}

// splitCRLF splits on \n and \r both, so progress that a tool redraws in place with
// \r arrives line by line.
func splitCRLF(data []byte, atEOF bool) (int, []byte, error) {
	for i, b := range data {
		if b == '\n' || b == '\r' {
			return i + 1, data[:i], nil
		}
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}
