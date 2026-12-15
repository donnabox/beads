// Package primememory formats persistent memory for bd prime and its BDP service.
package primememory

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"
)

// Render formats memories for injection, applying the given
// caps. maxCount bounds how many memories are emitted; maxChars bounds the
// total bytes of the emitted memory entries (the section header and elision
// banner are not counted against this budget). Both are 0 when uncapped.
// Caps apply at whole-memory boundaries and at least one memory is always
// emitted, so a single oversized memory can exceed maxChars rather than
// vanish. Keys are emitted in sorted order (the memory store keeps no
// timestamps, so alphabetical is the only stable order available); when
// entries are elided a banner ahead of the entries says how many and how to
// reach the rest, so a capped prime never silently drops context. The banner
// names only the cap that actually fired.
func Render(memories map[string]string, compact bool, maxCount, maxChars int) string {
	if len(memories) == 0 {
		return ""
	}
	keys := slices.Sorted(maps.Keys(memories))

	entries := make([]string, 0, len(keys))
	used := 0
	var countCapHit, charCapHit bool
	for _, k := range keys {
		if maxCount > 0 && len(entries) >= maxCount {
			countCapHit = true
			break
		}
		var entry string
		if compact {
			v := strings.ReplaceAll(memories[k], "\n", " ")
			if len(v) > 150 {
				// The compact budget is in bytes. Never split a UTF-8 code point.
				cut := 147
				for cut > 0 && !utf8.ValidString(v[:cut]) {
					cut--
				}
				v = v[:cut] + "..."
			}
			entry = fmt.Sprintf("- **%s**: %s\n", k, v)
		} else {
			entry = fmt.Sprintf("### %s\n%s\n\n", k, memories[k])
		}
		if maxChars > 0 && len(entries) > 0 && used+len(entry) > maxChars {
			charCapHit = true
			break
		}
		entries = append(entries, entry)
		used += len(entry)
	}

	elided := len(keys) - len(entries)
	var noteCount, noteChars int
	if countCapHit {
		noteCount = maxCount
	}
	if charCapHit {
		noteChars = maxChars
	}
	var sb strings.Builder
	if compact {
		if elided > 0 {
			sb.WriteString(fmt.Sprintf("\n## Memories (showing %d of %d)\n", len(entries), len(keys)))
			sb.WriteString(fmt.Sprintf("- %d more not shown (%s); browse with `bd memories <keyword>`\n", elided, primeMemoryCapNote(noteCount, noteChars)))
		} else {
			sb.WriteString("\n## Memories\n")
		}
	} else {
		if elided > 0 {
			sb.WriteString(fmt.Sprintf("\n## Persistent Memories (showing %d of %d, alphabetical)\n\n", len(entries), len(keys)))
		} else {
			sb.WriteString(fmt.Sprintf("\n## Persistent Memories (%d)\n\n", len(keys)))
		}
		sb.WriteString("Stored via `bd remember`. Update in place with `bd remember --key <key> \"new content\"`. Search with `bd memories <keyword>`. Remove with `bd forget <key>`.\n\n")
		if elided > 0 {
			sb.WriteString(fmt.Sprintf("> %d more memories are not shown here (%s). Browse the full set with `bd memories <keyword>` or recall one with `bd remember <key>`.\n\n", elided, primeMemoryCapNote(noteCount, noteChars)))
		}
	}
	for _, entry := range entries {
		sb.WriteString(entry)
	}
	return sb.String()
}

// primeMemoryCapNote names the active cap(s) for the elision banner.
func primeMemoryCapNote(maxCount, maxChars int) string {
	var parts []string
	if maxCount > 0 {
		parts = append(parts, fmt.Sprintf("max-memories=%d", maxCount))
	}
	if maxChars > 0 {
		parts = append(parts, fmt.Sprintf("max-memory-chars=%d", maxChars))
	}
	return "capped by " + strings.Join(parts, ", ")
}
