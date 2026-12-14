package graph

import "testing"

func TestMissingReadOnly(t *testing.T) {
	have := map[string]bool{}
	for _, r := range []string{"Mail.Read", "MailboxSettings.Read", "Calendars.Read", "Contacts.Read", "Files.Read.All", "Sites.Read.All", "User.Read.All", "Directory.Read.All"} {
		have[r] = true
	}

	if m := missing(have, RequiredRoles); len(m) != 0 {
		t.Fatalf("read-only set should satisfy backups, missing %v", m)
	}

	if m := missing(have, RestoreRoles); len(m) == 0 {
		t.Fatal("read-only set should not satisfy restore")
	}

	// The old Corso write set satisfies the read set.
	old := map[string]bool{"Mail.ReadWrite": true, "MailboxSettings.Read": true, "Calendars.ReadWrite": true, "Contacts.ReadWrite": true,
		"Files.ReadWrite.All": true, "Sites.FullControl.All": true, "User.Read.All": true, "Directory.Read.All": true}
	if m := missing(old, RequiredRoles); len(m) != 0 {
		t.Fatalf("write set should satisfy backups, missing %v", m)
	}

	if m := missing(old, RestoreRoles); len(m) != 0 {
		t.Fatalf("write set should satisfy restore, missing %v", m)
	}
}
