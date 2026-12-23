package msg

import "testing"

// The agent keys' messages put each value in its own field: the CLI tests
// reach few of them, as most are said only when an agent, a key or another
// devvm gets in the way.
func TestAgentKeyMessages(t *testing.T) {
	for _, tc := range []struct {
		m    M
		want string
	}{
		{AgentKeyChanged("k"), "agent_key_changed key=k"},
		{AgentKeyCopyRemoved("/c", "/t"), "agent_key_copy_removed path=/c target=/t"},
		{AgentKeyCopyStays("a", "/d", "w"), "agent_key_copy_stays agent=a dir=/d why=w"},
		{AgentKeyHeld(1, "f", "/t"), "agent_key_held count=1 files=f target=/t"},
		{AgentKeyHeld(2, "f", "/t"), "agent_key_held count=2 files=f target=/t"},
		{AgentKeyPassphrase("k"), "agent_key_passphrase key=k"},
		{AgentKeyShared("k", "o"), "agent_key_shared key=k other=o"},
		{AgentKeyStays("f", "/s"), "agent_key_stays fingerprint=f sock=/s"},
		{AgentKeyUnlisted("k"), "agent_key_unlisted key=k"},
		{AgentKeyUnpinned("k"), "agent_key_unpinned key=k"},
		{AgentKeyUnread("k"), "agent_key_unread key=k"},
		{AgentKeysBusy(), "agent_keys_busy"},
		{AgentKeysWaiting(), "agent_keys_waiting"},
		{AgentListFailed("/s"), "agent_list_failed sock=/s"},
		{KeyCopiesKept(1, "/d"), "key_copies_kept count=1 dir=/d"},
		{KeyCopiesKept(2, "/d"), "key_copies_kept count=2 dir=/d"},
		{KeyCopyDeletedLocked("f", "/c"), "key_copy_deleted_locked fingerprint=f path=/c"},
		{KeyCopyDeletedPlain("f", "/c"), "key_copy_deleted_plain fingerprint=f path=/c"},
		{KeyCopyDeletedPublic("/c"), "key_copy_deleted_public path=/c"},
		{KeyCopyDeletedUnread("/c"), "key_copy_deleted_unread path=/c"},
		{KeyCopyKept("/c", "r"), "key_copy_kept path=/c reason=r"},
		{KeyCopyUnknown("/c"), "key_copy_unknown path=/c"},
	} {
		if got := tc.m.Names(); got != tc.want {
			t.Errorf("%s, want %s", got, tc.want)
		}
		if tc.m.Text() == "" {
			t.Errorf("%s has no text", tc.want)
		}
	}
}
