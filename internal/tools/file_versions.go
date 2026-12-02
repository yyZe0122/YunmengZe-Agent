package tools

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/yyZe0122/yunmengze-agent/internal/platform/pathsecurity"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

const fileVersionCapacity = 256

type fileEntryID struct {
	parentDev, parentIno uint64
	leafDev, leafIno     uint64
}

type pathSegment struct {
	name, shortName string
	caseSensitive   bool
}

type fileTarget struct {
	exactPath string
	entryID   fileEntryID // zero on Windows, where exactPath is canonical
	segments  []pathSegment
	foldName  func(string) string
}

func (p pathSegment) matchesLongName(name string, foldName func(string) string) bool {
	return p.name == name || !p.caseSensitive && foldName(p.name) == foldName(name)
}

func (t fileTarget) sameExistingEntry(other fileTarget) bool {
	if t.exactPath == other.exactPath {
		return true
	}
	if t.entryID == (fileEntryID{}) || t.entryID != other.entryID || len(t.segments) == 0 {
		return false
	}
	leaf := t.segments[len(t.segments)-1]
	return leaf.matchesLongName(filepath.Base(other.exactPath), t.foldName)
}

func (t fileTarget) matchesMissingPath(volume string, names []string) bool {
	if len(t.segments) != len(names) || strings.ToUpper(filepath.VolumeName(t.exactPath)) != volume {
		return false
	}
	for i, segment := range t.segments {
		if segment.matchesLongName(names[i], t.foldName) {
			continue
		}
		if segment.shortName == "" || foldSimpleFileName(segment.shortName) != foldSimpleFileName(names[i]) {
			return false
		}
	}
	return true
}

type fileVersionKey struct {
	sessionID string
	path      string
}

type fileVersionProof struct {
	target fileTarget
	hash   string
	slot   int
}

type fileReadTicket struct {
	sessionID string
	target    fileTarget
	stale     bool
}

// FileVersions holds in-memory file proofs for one engine. Its zero value is ready to use.
type FileVersions struct {
	mu       sync.Mutex
	inFlight map[string]map[*fileReadTicket]struct{}
	proofs   map[fileVersionKey]fileVersionProof
	fifo     [fileVersionCapacity]fileVersionKey
	next     int
}

func (v *FileVersions) lookupExisting(sessionID string, target fileTarget) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.proofs[v.existingKey(sessionID, target)].hash
}

// existingKey is called with mu held. Aliases on Unix must share both the
// parent and leaf inode as well as the leaf name's filesystem equivalence.
func (v *FileVersions) existingKey(sessionID string, target fileTarget) fileVersionKey {
	key := fileVersionKey{sessionID: sessionID, path: target.exactPath}
	if _, exists := v.proofs[key]; exists || target.entryID == (fileEntryID{}) {
		return key
	}
	for recorded, proof := range v.proofs {
		if recorded.sessionID == sessionID && target.sameExistingEntry(proof.target) {
			return recorded
		}
	}
	return key
}

func (v *FileVersions) hasMissingProof(sessionID, path string) bool {
	volume, names := filePathParts(path)
	volume = strings.ToUpper(volume)
	v.mu.Lock()
	defer v.mu.Unlock()
	for key, proof := range v.proofs {
		if key.sessionID == sessionID && proof.target.matchesMissingPath(volume, names) {
			return true
		}
	}
	return false
}

func (v *FileVersions) beginRead(sessionID string, target fileTarget) *fileReadTicket {
	v.mu.Lock()
	defer v.mu.Unlock()
	ticket := &fileReadTicket{sessionID: sessionID, target: target}
	if v.inFlight == nil {
		v.inFlight = make(map[string]map[*fileReadTicket]struct{})
	}
	if v.inFlight[sessionID] == nil {
		v.inFlight[sessionID] = make(map[*fileReadTicket]struct{})
	}
	v.inFlight[sessionID][ticket] = struct{}{}
	return ticket
}

func (v *FileVersions) cancelRead(ticket *fileReadTicket) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.removeRead(ticket)
}

// removeRead is called with mu held.
func (v *FileVersions) removeRead(ticket *fileReadTicket) {
	reads := v.inFlight[ticket.sessionID]
	delete(reads, ticket)
	if len(reads) == 0 {
		delete(v.inFlight, ticket.sessionID)
	}
}

func (v *FileVersions) finishRead(ctx context.Context, ticket *fileReadTicket, hash string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.removeRead(ticket)
	if err := ctx.Err(); err != nil {
		return err
	}
	if !ticket.stale {
		v.put(ticket.sessionID, ticket.target, ticket.target, hash)
	}
	return nil
}

func (v *FileVersions) recordWrite(sessionID string, previous, published fileTarget, hash string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for ticket := range v.inFlight[sessionID] {
		if previous.sameExistingEntry(ticket.target) || published.sameExistingEntry(ticket.target) {
			ticket.stale = true
			v.removeRead(ticket)
		}
	}
	// Publication still invalidates reads if an external filesystem change
	// prevents sampling the new directory entry.
	if published.exactPath != "" {
		v.put(sessionID, previous, published, hash)
	}
}

// put is called with mu held. Refreshing an alias replaces its old key in place.
func (v *FileVersions) put(sessionID string, previous, target fileTarget, hash string) {
	if v.proofs == nil {
		v.proofs = make(map[fileVersionKey]fileVersionProof, fileVersionCapacity)
	}
	key := fileVersionKey{sessionID: sessionID, path: target.exactPath}
	recorded := key
	if _, exists := v.proofs[key]; !exists {
		recorded = v.existingKey(sessionID, previous)
	}
	old, exists := v.proofs[recorded]
	slot := old.slot
	if exists {
		delete(v.proofs, recorded)
	} else {
		slot = v.next
		delete(v.proofs, v.fifo[slot])
		v.next = (slot + 1) % fileVersionCapacity
	}
	v.fifo[slot] = key
	v.proofs[key] = fileVersionProof{target: target, hash: hash, slot: slot}
}

func resolveFileTarget(path string) (string, error) {
	_, name := filepath.Split(path)
	parent, err := pathsecurity.ResolveExisting(filepath.Dir(path))
	if parent == "" {
		return "", err
	}
	// The leaf may itself be a link. Publication replaces that directory entry.
	return filepath.Join(parent, name), err
}

func filePathParts(path string) (string, []string) {
	volume := filepath.VolumeName(path)
	sep := string(filepath.Separator)
	rest := strings.TrimPrefix(path[len(volume):], sep)
	if rest == "" {
		return volume, nil
	}
	return volume, strings.Split(rest, sep)
}

func foldSimpleFileName(name string) string {
	if !utf8.ValidString(name) {
		return name
	}
	return strings.Map(func(r rune) rune {
		minimum := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			minimum = min(minimum, next)
		}
		return minimum
	}, name)
}

func foldDarwinFileName(name string) string {
	return foldSimpleFileName(norm.NFC.String(name))
}

var linuxFileCase = cases.Fold()

func foldLinuxFileName(name string) string {
	if !utf8.ValidString(name) {
		return name
	}
	decomposed := strings.Map(func(r rune) rune {
		if isDefaultIgnorable(r) {
			return -1
		}
		return r
	}, norm.NFD.String(name))
	return norm.NFD.String(linuxFileCase.String(decomposed))
}

// Linux casefold uses NFDICF, which also removes Unicode default ignorables.
func isDefaultIgnorable(r rune) bool {
	if unicode.In(r, unicode.White_Space, unicode.Prepended_Concatenation_Mark) ||
		r >= 0xfff9 && r <= 0xfffb || r >= 0x13430 && r <= 0x1343f {
		return false
	}
	return unicode.In(r, unicode.Other_Default_Ignorable_Code_Point, unicode.Cf, unicode.Variation_Selector)
}
