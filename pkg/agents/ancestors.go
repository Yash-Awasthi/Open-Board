package agents

import (
	"slices"
	"strings"
)

// Ancestors lists up to limit processes above pid, nearest first, pid included.
func Ancestors(pid, limit int) []int {
	parent := parents()
	var chain []int
	for pid > 1 && len(chain) < limit && !slices.Contains(chain, pid) {
		chain = append(chain, pid)
		pid = parent(pid)
	}
	return chain
}

// Session is a registered agent as a hook has to recognise it.
type Session struct {
	Name, ID string
	HostPID  int
}

// FindSession names the agent whose app runs a hook. The session id decides when
// it is known; otherwise the app's process does, among hosts. One app may run
// several sessions, and a wrong guess would hand one the other's locks and mail.
// app names one whose hooks may share no process with its sessions: then the
// only session of that app is taken.
func FindSession(list []Session, id string, hosts []int, app string) string {
	var here, unbound, named []string
	for _, a := range list {
		if id != "" && a.ID == id {
			return a.Name
		}
		if app != "" && (a.Name == app || strings.HasPrefix(a.Name, app+"-")) {
			named = append(named, a.Name)
		}
		if a.HostPID > 1 && slices.Contains(hosts, a.HostPID) {
			here = append(here, a.Name)
			if a.ID == "" {
				unbound = append(unbound, a.Name)
			}
		}
	}
	switch {
	case len(unbound) == 1:
		return unbound[0]
	case len(here) == 1 || len(here) > 1 && len(hosts) == 1:
		return here[0]
	case len(here) == 0 && len(named) == 1:
		return named[0]
	}
	return ""
}
