package platform

import (
	"errors"
	"os"
	"strconv"
	"strings"
)

// ProcessParent returns the pid of the running process pid's parent, from
// /proc's stat: its fourth field, counted from the last ")", as the
// command's name can hold spaces and parentheses itself.
func ProcessParent(pid int) (int, error) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat") //nolint:forbidigo // /proc
	if err != nil {
		return 0, err
	}
	i := strings.LastIndexByte(string(b), ')')
	if i < 0 {
		return 0, errors.New("bad /proc stat")
	}
	f := strings.Fields(string(b[i+1:]))
	if len(f) < 2 {
		return 0, errors.New("short /proc stat")
	}
	return strconv.Atoi(f[1])
}
