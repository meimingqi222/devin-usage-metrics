package accounts

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/credentialid"
)

type SyncResult struct {
	Added, Updated, Removed, Protected, Total int
	Skipped                                   []SkippedAccount
}

type credentialChange struct {
	path     string
	data     []byte
	modified int64
	remove   bool
}

type credentialUndo struct {
	path     string
	data     []byte
	modified time.Time
	existed  bool
}

// ApplySync reconciles saved accounts. It never writes an agent's live store,
// and a remote change cannot replace/remove the account currently in use.
func (s *Store) ApplySync(remote Backup) (result SyncResult, err error) {
	if err = validateBackup(remote); err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	if !s.data.Enabled {
		return result, ErrDisabled
	}
	local, _, err := s.snapshotLocked()
	if err != nil {
		return result, err
	}
	merged := MergeSync(Syncable(local), Syncable(remote))
	if err = validateBackup(merged); err != nil {
		return
	}
	// A remote copy whose identity field is binary noise cannot name an
	// account; filing it creates a record nothing can match again, and every
	// sync retry repeats it.
	kept := merged.Entries[:0]
	for _, e := range merged.Entries {
		if implausibleIdentity(e) {
			continue
		}
		kept = append(kept, e)
	}
	merged.Entries = kept
	wanted := map[string]BackupEntry{}
	for _, e := range merged.Entries {
		if key := syncIdentity(e); key != "" {
			wanted[key] = e
		}
	}
	// byID finds an incoming entry by the profile ID it would be filed under.
	// A saved copy whose claim this device can no longer read (an agent
	// blanked the identity fields) has no sync key, so the key lookup below
	// misses it even though the entry is the same record.
	byID := make(map[string]BackupEntry, len(merged.Entries))
	for _, e := range merged.Entries {
		byID[backupIdentity(e)] = e
	}
	identityStables := map[string][]string{}
	for _, p := range s.data.Profiles {
		if stable := profileStableForSync(p, nil); stable != "" {
			identityStables[p.Provider] = append(identityStables[p.Provider], stable)
		}
	}
	for _, e := range merged.Entries {
		if stable := syncStableOf(e); stable != "" {
			identityStables[e.Provider] = append(identityStables[e.Provider], stable)
		}
	}
	profiles := make([]Profile, 0, len(s.data.Profiles)+len(wanted))
	var changes []credentialChange
	var skipped []SkippedAccount
	for _, p := range s.data.Profiles {
		doc, readErr := s.readCredential(p)
		if readErr != nil {
			// One broken record used to fail every sync. Another device's
			// copy of the same account restores it; otherwise the record is
			// kept as it is and reported, never treated as deleted.
			key := profileSyncKey(p, nil)
			e, exists := BackupEntry{}, false
			if foundKey, cand, ok := findWantedSyncEntry(wanted, p.Provider, profileStableForSync(p, nil), identityStables[p.Provider]); ok {
				e, exists, key = cand, true, foundKey
			}
			if !exists {
				// The copy is unreadable, so its own key cannot be derived here;
				// an incoming entry that derives this record's ID is still the same
				// account and restores it.
				if cand, ok := byID[p.Provider+"/"+p.ID]; ok {
					stable := profileStableForSync(p, nil)
					if stableParts(stable) != 1 || !bareIdentityAmbiguous(identityStables[p.Provider], stable) {
						e, exists, key = cand, true, syncIdentity(cand)
					}
				}
			}
			if key != "" && exists && s.active[p.Provider] != p.ID {
				incoming := backupDocument(e, p.Kind)
				raw, marshalErr := json.Marshal(incoming)
				if marshalErr != nil {
					return result, errors.New("invalid account document")
				}
				delete(wanted, key)
				changes = append(changes, credentialChange{path: s.credentialPath(p.Provider, p.ID), data: raw, modified: e.ModifiedAt})
				p.Name, p.NameModifiedAt = e.Name, e.NameModifiedAt
				p.ModifiedAt, p.Credentials = e.ModifiedAt, docHash(incoming)
				adoptIncomingIdentity(&p, p.Provider, incoming)
				result.Updated++
				profiles = append(profiles, p)
				continue
			}
			delete(wanted, key) // never file a second record under this ID
			skipped = append(skipped, skippedFor(p, readErr))
			profiles = append(profiles, p)
			continue
		}
		key := profileSyncKey(p, doc)
		e, exists := BackupEntry{}, false
		if foundKey, cand, ok := findWantedSyncEntry(wanted, p.Provider, profileStableForSync(p, doc), identityStables[p.Provider]); ok {
			e, exists, key = cand, true, foundKey
		}
		adopted := false
		if !exists {
			// Same record, seen through an incoming entry that still carries the
			// claim this copy lost: adopt it instead of treating the copy's own
			// file as a foreign conflict.
			if cand, ok := byID[p.Provider+"/"+p.ID]; ok {
				stable := profileStableForSync(p, doc)
				if stableParts(stable) != 1 || !bareIdentityAmbiguous(identityStables[p.Provider], stable) {
					e, exists, adopted = cand, true, true
				}
			}
		}
		active := s.active[p.Provider] == p.ID
		if !exists {
			if merged.Deleted[key] > 0 {
				if active {
					result.Protected++
				} else {
					changes = append(changes, credentialChange{path: s.credentialPath(p.Provider, p.ID), remove: true})
					result.Removed++
					continue
				}
			}
			profiles = append(profiles, p)
			continue
		}
		if adopted {
			delete(wanted, syncIdentity(e))
		}
		delete(wanted, key)
		incoming := backupDocument(e, p.Kind)
		updated := p.Name != e.Name
		p.Name, p.NameModifiedAt = e.Name, e.NameModifiedAt
		if docHash(doc) != docHash(incoming) {
			if active {
				result.Protected++
			} else {
				raw, marshalErr := json.Marshal(incoming)
				if marshalErr != nil {
					return result, errors.New("invalid account document")
				}
				changes = append(changes, credentialChange{path: s.credentialPath(p.Provider, p.ID), data: raw, modified: e.ModifiedAt})
				p.ModifiedAt = e.ModifiedAt
				p.Credentials = docHash(incoming)
				adoptIncomingIdentity(&p, p.Provider, incoming)
				updated = true
			}
		}
		if updated {
			result.Updated++
		}
		profiles = append(profiles, p)
	}
	for _, e := range merged.Entries {
		if _, exists := wanted[syncIdentity(e)]; !exists {
			continue
		}
		id := credentialid.Of(e.Provider, e.Credential)
		kind := "file"
		if runtime.GOOS == "darwin" && (e.Provider == "claude" || e.Provider == "antigravity") {
			kind = "keychain"
		}
		pid := profileID(e.Provider, id, e.Credential, docHash(e.Credential))
		// An entry can derive the ID of a record this pass could not match: the
		// record's own copy is unreadable, or its sync key changed shape. File the
		// credential into that record; a second record under the same ID lists the
		// same account twice and lets one row hide the other.
		if at := indexProfile(profiles, e.Provider, pid); at >= 0 {
			if s.active[e.Provider] == pid {
				result.Protected++
				continue
			}
			if stable := profileStableForSync(profiles[at], nil); stableParts(stable) == 1 && bareIdentityAmbiguous(identityStables[e.Provider], stable) {
				// A bare email key collides across workspaces. Leaving the remote
				// copy unapplied is safer than using it to restore whichever local
				// record happened to carry that ambiguous key.
				result.Protected++
				continue
			}
			incoming := backupDocument(e, profiles[at].Kind)
			raw, marshalErr := json.Marshal(incoming)
			if marshalErr != nil {
				return result, errors.New("invalid account document")
			}
			changes = append(changes, credentialChange{path: s.credentialPath(e.Provider, pid), data: raw, modified: e.ModifiedAt})
			profiles[at].Name, profiles[at].NameModifiedAt = e.Name, e.NameModifiedAt
			profiles[at].ModifiedAt, profiles[at].Credentials = e.ModifiedAt, docHash(incoming)
			adoptIncomingIdentity(&profiles[at], e.Provider, incoming)
			result.Updated++
			continue
		}
		p := Profile{ID: pid, Provider: e.Provider, Kind: kind, Label: credentialid.Label(e.Provider, id), Email: id.Email, StableID: id.Stable, Plan: id.Plan, Name: e.Name, NameModifiedAt: e.NameModifiedAt, ModifiedAt: e.ModifiedAt, CreatedAt: time.Now().Unix(), Credentials: docHash(e.Credential), Imported: true}
		path := s.credentialPath(p.Provider, p.ID)
		if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
			// No profile above claimed this path, so it is a leftover from an
			// interrupted import rather than a saved copy in use. Keep it aside
			// and let the incoming entry have the ID instead of failing the whole
			// sync with an error the user cannot act on.
			orphan := path + ".orphan-" + time.Now().UTC().Format("20060102T150405.000000000")
			if renameErr := os.Rename(path, orphan); renameErr != nil {
				return result, ErrBackupFileConflict
			}
		}
		raw, marshalErr := json.Marshal(backupDocument(e, kind))
		if marshalErr != nil {
			return result, errors.New("invalid account document")
		}
		changes = append(changes, credentialChange{path: path, data: raw, modified: e.ModifiedAt})
		profiles = append(profiles, p)
		result.Added++
	}
	if len(profiles) > MaxBackupAccounts {
		return result, ErrTooManySavedAccounts
	}
	beforeProfiles, beforeDeleted := s.data.Profiles, s.data.Deleted
	undos := make([]credentialUndo, 0, len(changes))
	defer func() {
		if err == nil {
			return
		}
		s.data.Profiles, s.data.Deleted = beforeProfiles, beforeDeleted
		var rollbackErr error
		for i := len(undos) - 1; i >= 0; i-- {
			u := undos[i]
			if u.existed {
				if e := writePrivate(u.path, u.data); e != nil {
					rollbackErr = errors.Join(rollbackErr, e)
					continue
				}
				rollbackErr = errors.Join(rollbackErr, os.Chtimes(u.path, u.modified, u.modified))
			} else if e := os.Remove(u.path); !os.IsNotExist(e) {
				rollbackErr = errors.Join(rollbackErr, e)
			}
		}
		if rollbackErr != nil {
			err = errors.New("account sync failed; saved credentials could not all be restored")
		}
		result = SyncResult{}
	}()
	for _, change := range changes {
		u := credentialUndo{path: change.path}
		info, statErr := os.Stat(change.path)
		if statErr == nil {
			u.data, err = os.ReadFile(change.path)
			if err != nil {
				return
			}
			u.existed, u.modified = true, info.ModTime()
		} else if !os.IsNotExist(statErr) {
			return result, statErr
		}
		undos = append(undos, u)
		if change.remove {
			err = os.Remove(change.path)
		} else {
			err = writePrivate(change.path, change.data)
			if err == nil {
				stamp := time.Unix(0, change.modified)
				err = os.Chtimes(change.path, stamp, stamp)
			}
		}
		if err != nil {
			return
		}
	}
	s.data.Profiles, s.data.Deleted = profiles, maps.Clone(merged.Deleted)
	err = s.saveLocked()
	result.Total = len(merged.Entries)
	for _, p := range profiles {
		if len(p.Name) > maxSyncNameBytes {
			skipped = append(skipped, SkippedAccount{Provider: p.Provider, ProfileID: p.ID, Label: p.Label, Reason: SkipInvalidName})
		}
	}
	result.Skipped = skipped
	return
}

// indexProfile finds a record by provider and ID in a rebuilt profile list.
func indexProfile(profiles []Profile, provider, id string) int {
	for i := range profiles {
		if profiles[i].Provider == provider && profiles[i].ID == id {
			return i
		}
	}
	return -1
}

func backupDocument(e BackupEntry, kind string) map[string]any {
	doc := adaptCredential(e.Provider, e.Credential, credentialKind(e.Credential), kind)
	id := credentialid.Of(e.Provider, e.Credential)
	if id.Email != "" && credentialid.Of(e.Provider, doc).Email == "" {
		doc = maps.Clone(doc)
		doc["email"] = id.Email
	}
	return doc
}

// adoptIncomingIdentity upgrades profile metadata when a compatible sync
// entry carries stronger account evidence than the record previously had.
// It never downgrades a richer stable key to a poorer one.
func adoptIncomingIdentity(p *Profile, provider string, doc map[string]any) {
	id := credentialid.Of(provider, doc)
	if id.Email != "" && !strings.EqualFold(p.Email, id.Email) {
		p.Email = id.Email
	}
	if stableUpgrade(p.StableID, id.Stable) {
		p.StableID = id.Stable
	}
	if id.Plan != "" {
		p.Plan = id.Plan
	}
	if p.Name == "" && id.Stable != "" {
		p.Label = profileLabel(provider, id, p.ID)
	}
}

// Skip reasons for a saved record that cannot take part in sync or export.
const (
	SkipMissingCopy = "missing_copy"
	SkipUnreadable  = "unreadable"
	SkipInvalidName = "invalid_name"
)

// SkippedAccount names a saved record left out of a sync or export and why.
type SkippedAccount struct {
	Provider, ProfileID, Label, Reason string
}

// MaxAccountNameRunes caps a rename well under the sync format's 512 bytes.
const MaxAccountNameRunes = 128

// TombstoneRetention and MaxTombstones bound the deletion records.
const (
	TombstoneRetention = 180 * 24 * time.Hour
	MaxTombstones      = 4096
)

// maxSyncNameBytes is validateBackup's name limit.
const maxSyncNameBytes = 512

// Unsyncable lists saved records a sync or export would leave out.
func (s *Store) Unsyncable() []SkippedAccount {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	_, skipped, _ := s.snapshotLocked()
	return skipped
}

func skippedFor(p Profile, err error) SkippedAccount {
	reason := SkipUnreadable
	if errors.Is(err, os.ErrNotExist) {
		reason = SkipMissingCopy
	}
	return SkippedAccount{Provider: p.Provider, ProfileID: p.ID, Label: p.DisplayName(), Reason: reason}
}

// pruneTombstones drops deletion records past the retention window and
// keeps the newest MaxTombstones. Without a bound the merged records only
// grew, and past 4096 every snapshot failed validation on every device. A
// device offline longer than the window can bring back an account deleted
// meanwhile; that is the accepted cost.
func pruneTombstones(deleted map[string]int64, now time.Time) map[string]int64 {
	cutoff := now.Add(-TombstoneRetention).UnixNano()
	for key, at := range deleted {
		if at < cutoff {
			delete(deleted, key)
		}
	}
	if len(deleted) <= MaxTombstones {
		return deleted
	}
	keys := make([]string, 0, len(deleted))
	for key := range deleted {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if deleted[keys[i]] != deleted[keys[j]] {
			return deleted[keys[i]] > deleted[keys[j]]
		}
		return keys[i] < keys[j]
	})
	for _, key := range keys[MaxTombstones:] {
		delete(deleted, key)
	}
	return deleted
}
