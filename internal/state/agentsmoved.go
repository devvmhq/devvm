package state

import (
	"errors"
	"io/fs"
	"maps"

	"github.com/devvmhq/devvm/internal/paths"
)

// AgentMoved is what devvm copied of an agent's folders that an older
// devvm kept into paths.Dirs.AgentDirs.
type AgentMoved struct {
	// Dirs is the identity of the AgentDirs they were copied into
	// (platform.FolderID): the hashes say nothing of another one made there.
	Dirs string `json:"dirs"`
	// Hashes are what each folder held when it was copied, by its path
	// relative to the home folder.
	Hashes map[string]string `json:"hashes"`
}

// AgentsMoved is each agent's AgentMoved, by its name.
type AgentsMoved map[string]AgentMoved

type agentsMovedFile struct {
	Agents AgentsMoved `json:"agents"`
}

// ReadAgentsMoved reads agents-moved.json: none when there's no file, or
// when it's corrupt, as a folder with no hash is compared with its copy and
// never deleted while the two differ.
func ReadAgentsMoved(d paths.Dirs) (AgentsMoved, error) {
	var f agentsMovedFile
	err := readJSON(d.AgentsMoved(), &f)
	if _, corrupt := errors.AsType[*CorruptError](err); corrupt || errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return f.Agents, err
}

// SetAgentMoved replaces what agent has in the file, one without hashes
// taking the agent out. Its caller holds the agent store's lock
// (paths.Dirs.AgentStoreLock): it reads the file, then writes it whole.
func SetAgentMoved(d paths.Dirs, agent string, moved AgentMoved) error {
	all, err := ReadAgentsMoved(d)
	if err != nil {
		return err
	}
	was := all[agent]
	if maps.Equal(was.Hashes, moved.Hashes) && (was.Dirs == moved.Dirs || len(moved.Hashes) == 0) {
		return nil
	}
	if all == nil {
		all = AgentsMoved{}
	}
	if len(moved.Hashes) == 0 {
		delete(all, agent)
	} else {
		all[agent] = moved
	}
	return writeJSON(d.AgentsMoved(), agentsMovedFile{all})
}
