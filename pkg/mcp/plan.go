package mcp

import (
	"regexp"
	"strconv"
	"strings"
)

type planned struct {
	Title string `json:"title"`
	After []int  `json:"after,omitempty"`
}

var (
	bullet = regexp.MustCompile(`^(?:[-*]|\d+[.)])\s+`)
	needs  = regexp.MustCompile(`\s\[(\d+(?:\s*,\s*\d+)*)\]$`)
)

// planLines reads one task from each line that says something. "Wire it up [1,2]"
// needs the first two.
func planLines(text string) (plan []planned) {
	for _, line := range strings.Split(text, "\n") {
		if line = bullet.ReplaceAllString(strings.TrimSpace(line), ""); line == "" {
			continue
		}
		var p planned
		if m := needs.FindStringSubmatchIndex(line); m != nil {
			for _, n := range strings.Split(line[m[2]:m[3]], ",") {
				number, _ := strconv.Atoi(strings.TrimSpace(n))
				p.After = append(p.After, number)
			}
			line = strings.TrimSpace(line[:m[0]])
		}
		p.Title = line
		plan = append(plan, p)
	}
	return plan
}
