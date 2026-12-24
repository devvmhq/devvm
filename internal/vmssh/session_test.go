package vmssh

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/backend"
)

// A session's arguments, as OpenSSH itself reads them (ssh -G): a
// connection of its own, the host key pinned, and the agent forwarded only
// when one is given, which no option of the backend's changes, as ssh takes
// an option's first value.
func TestSessionArgs(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("no ssh here")
	}
	s := SSH{VM: "devvm-w-0123456789abcd", User: "u", Key: "/k/user", KnownHosts: "/k/known_hosts", Port: 60022}
	hostile := []backend.SSHOption{{Key: "StrictHostKeyChecking", Value: "no"}, {Key: "ForwardAgent", Value: "yes"}, {Key: "ControlPath", Value: "/x/ssh.sock"}, {Key: "Ciphers", Value: `"^aes128-gcm@openssh.com"`}}
	for _, c := range []struct {
		agent string
		want  map[string]string
	}{
		{"", map[string]string{"forwardagent": "no", "identityagent": "none"}},
		{"/r/agent relay.sock", map[string]string{"forwardagent": "/r/agent relay.sock", "identityagent": "/r/agent relay.sock"}},
	} {
		args := s.SessionArgs("cd '/p' && exec \"$SHELL\" --login", c.agent, hostile)
		if args[len(args)-1] != "cd '/p' && exec \"$SHELL\" --login" {
			t.Fatalf("the command isn't last: %q", args)
		}
		out, err := exec.CommandContext(t.Context(), "ssh", append([]string{"-G"}, args[:len(args)-1]...)...).Output() //nolint:gosec // the test's own arguments
		if err != nil {
			t.Fatalf("ssh -G: %v", err)
		}
		got := map[string]string{}
		for line := range strings.Lines(string(out)) {
			k, v, _ := strings.Cut(strings.TrimSpace(line), " ")
			got[k] = v
		}
		c.want["controlmaster"], c.want["stricthostkeychecking"], c.want["hostkeyalias"] = "false", "true", string(s.VM)
		c.want["port"], c.want["user"], c.want["hostname"] = "60022", "u", Loopback
		for k, v := range c.want {
			if got[k] != v {
				t.Errorf("agent %q: %s %q, want %q", c.agent, k, got[k], v)
			}
		}
		if cp := got["controlpath"]; cp != "" && cp != "none" {
			t.Errorf("agent %q: controlpath %q", c.agent, cp)
		}
		if !strings.HasPrefix(got["ciphers"], "aes128-gcm@openssh.com") {
			t.Errorf("the backend's own option: ciphers %q", got["ciphers"])
		}
	}
}
