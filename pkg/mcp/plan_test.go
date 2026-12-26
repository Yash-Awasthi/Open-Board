package mcp

import (
	"fmt"
	"testing"
)

func TestPlanLines(t *testing.T) {
	got := fmt.Sprint(planLines("1. Parse the file\n\n- Check a[1]\n  * Wire it up [1, 2]\r\n3) Ship [3]"))
	if want := "[{Parse the file []} {Check a[1] []} {Wire it up [1 2]} {Ship [3]}]"; got != want {
		t.Fatalf("%s\nwant %s", got, want)
	}
	if one := planLines("Keep x [1]"); len(one) != 1 {
		t.Fatal(one)
	}
}
