package main

import (
	"io"
	"slices"
	"strings"

	"github.com/devvmhq/devvm/internal/stubtest/stubkey"
	"github.com/devvmhq/devvm/internal/stubtest/stubstate"
)

// sshAgent stands in for ssh-agent. It logs every call to $STUB_LOG, and
// with -a SOCKET "runs" an agent there, with no keys: the state's agent.
func sshAgent(c *call) int {
	c.log()
	if c.arg(0) != "-a" || c.arg(1) == "" {
		return 1
	}
	return c.status(c.update(func(st *stubstate.State) error {
		st.Agent = &stubstate.Agent{Socket: c.arg(1)}
		return nil
	}))
}

// sshAdd stands in for ssh-add. It logs every call to $STUB_LOG with the
// agent it was given (SOCK=$SSH_AUTH_SOCK), and only the ssh-agent
// stub's agent runs (exit 2 for any other). It takes the test keys that
// stub key prints, from a file or, for -, from its input: added, a key is
// logged again as key:<name> and held once. -l lists the keys held, -L
// their public halves, and -d deletes the key whose public half it gets.
// Its switch:
//
//	ssh-add-hangs   adding a key hangs (touching hanging first), as a
//	                question for its passphrase does
func sshAdd(c *call) int {
	c.log("SOCK=" + c.agent())
	st, err := c.state()
	if err != nil {
		return c.status(err)
	}
	if st.Agent == nil || c.agent() != st.Agent.Socket {
		return 2
	}
	switch c.arg(0) {
	case "-l", "-L":
		if len(st.Agent.Keys) == 0 {
			c.print("The agent has no identities.\n")
			return 1
		}
		for _, k := range st.Agent.Keys {
			if c.arg(0) == "-L" {
				k = stubkey.Public(strings.Fields(k)[2])
			}
			c.print(k + "\n")
		}
		return 0
	}
	name, err := sshKey(c)
	if err != nil {
		return c.status(err)
	}
	words := slices.Concat([]string{"ssh-add"}, c.args[:max(0, len(c.args)-1)], []string{"key:" + name})
	c.logLine(c.getenv("STUB_LOG"), strings.Join(words, " "))
	if c.arg(0) != "-d" && c.on("ssh-add-hangs") {
		return c.hang()
	}
	return c.status(c.update(func(st *stubstate.State) error {
		if st.Agent == nil {
			return errStatus(2)
		}
		held := "256 " + stubkey.Fingerprint(name) + " " + name + " (ED25519)"
		st.Agent.Keys = slices.DeleteFunc(st.Agent.Keys, func(k string) bool { return k == held })
		if c.arg(0) != "-d" {
			st.Agent.Keys = append(st.Agent.Keys, held)
		}
		return nil
	}))
}

// sshKey is the name of the test key in the file that c's last argument
// names, or in its input for -.
func sshKey(c *call) (string, error) {
	var data []byte
	var err error
	if c.last() == "-" {
		data, err = io.ReadAll(io.LimitReader(c.stdin, 64<<10))
	} else {
		data, err = readFile(c.last())
	}
	if err != nil {
		return "", err
	}
	name, ok := stubkey.Name(data)
	if !ok {
		return "", errStatus(1)
	}
	return name, nil
}
