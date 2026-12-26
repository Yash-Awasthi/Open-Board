//go:build !windows

package station

import (
	"fmt"
	"os"
	"strings"
)

// freeMemory reads /proc, so elsewhere than on Linux it does not know.
func freeMemory() (percent int, ok bool) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, false
	}
	var total, available int
	for _, line := range strings.Split(string(data), "\n") {
		if name, value, found := strings.Cut(line, ":"); found && name == "MemTotal" {
			fmt.Sscan(value, &total)
		} else if name == "MemAvailable" {
			fmt.Sscan(value, &available)
		}
	}
	if total == 0 || available == 0 {
		return 0, false
	}
	return available * 100 / total, true
}
