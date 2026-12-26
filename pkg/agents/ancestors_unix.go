//go:build !windows

package agents

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

func parents() func(int) int {
	return func(pid int) int {
		var text string
		if stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
			// The name before the last ")" may itself hold spaces and brackets.
			if f := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:])); len(f) > 1 {
				text = f[1]
			}
		} else if out, err := exec.Command("ps", "-o", "ppid=", "-p", strconv.Itoa(pid)).Output(); err == nil {
			text = strings.TrimSpace(string(out))
		}
		n, _ := strconv.Atoi(text)
		return n
	}
}
