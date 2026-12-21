package bdpbead

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/types"
)

// Only fixed-length intervals that round-trip through a BIGINT nanosecond
// count can be used as native gate timeouts. Never approximate a calendar
// month or round a decimal through a floating-point representation.
var gateInterval = regexp.MustCompile(`^P(?:(\d+)W|(?:(\d+)D)?(?:T(?:(\d+)H)?(?:(\d+)M)?(?:(\d+)(?:\.(\d{1,9}))?S)?)?)$`)

func gateTimeout(s string) (time.Duration, error) {
	parts := gateInterval.FindStringSubmatch(s)
	if parts == nil || s == "P" || strings.HasSuffix(s, "T") {
		return 0, ErrInvalidValue
	}
	var total time.Duration
	for i, unit := range []time.Duration{7 * 24 * time.Hour, 24 * time.Hour, time.Hour, time.Minute, time.Second, time.Nanosecond} {
		digits := parts[i+1]
		if digits == "" {
			continue
		}
		if unit == time.Nanosecond {
			digits += strings.Repeat("0", 9-len(digits))
		}
		n, err := strconv.ParseInt(digits, 10, 64)
		if err != nil || n > int64((math.MaxInt64-total)/unit) {
			return 0, ErrInvalidValue
		}
		total += time.Duration(n) * unit
	}
	return total, nil
}

// Native Gate rows have no formula columns. The insert path also collapses
// empty wait conditions and arrays. Keep just those distinctions and the
// exact duration spelling in a private extension, never a second Issue body.
func gateExtension(row *types.Issue, body Object) (json.RawMessage, error) {
	extra := Object{}
	for _, name := range []string{"sourceFormula", "sourceLocation", "timeout", "awaitId", "awaitType", "waiters"} {
		raw, ok := body[name]
		if !ok {
			continue
		}
		switch name {
		case "awaitId":
			if row.AwaitID != "" {
				continue
			}
		case "awaitType":
			if row.AwaitType != "" {
				continue
			}
		case "waiters":
			if len(row.Waiters) != 0 {
				continue
			}
		}
		extra[name] = raw
	}
	if len(extra) == 0 {
		return nil, nil
	}
	return json.Marshal(map[string]Object{"gateV1": extra})
}

// Fail closed on unexpected keys or a disagreement with the native columns.
// In particular the private extension cannot supply an arbitrary body field.
func readGateExtension(row *types.Issue, md Object, fields map[string]any) error {
	raw, present := md[privateKey]
	if !present && (row.IssueType != types.TypeGate || row.Timeout == 0) {
		return nil
	}
	if row.IssueType != types.TypeGate {
		return ErrInvalidValue
	}
	var envelope, extra Object
	if present {
		if json.Unmarshal(raw, &envelope) != nil || len(envelope) != 1 || json.Unmarshal(envelope["gateV1"], &extra) != nil || len(extra) == 0 {
			return ErrInvalidValue
		}
		delete(md, privateKey)
	}
	for k, v := range extra {
		if string(v) == "null" {
			return ErrInvalidValue
		}
		if k == "waiters" {
			var names []string
			if json.Unmarshal(v, &names) != nil || names == nil || len(names) != 0 || len(row.Waiters) != 0 {
				return ErrInvalidValue
			}
			fields[k] = names
			continue
		}
		var s string
		if json.Unmarshal(v, &s) != nil {
			return ErrInvalidValue
		}
		switch k {
		case "sourceFormula", "sourceLocation":
		case "timeout":
			d, err := gateTimeout(s)
			if err != nil || d != row.Timeout {
				return ErrInvalidValue
			}
		case "awaitId":
			if s != "" || row.AwaitID != "" {
				return ErrInvalidValue
			}
		case "awaitType":
			if s != "" || row.AwaitType != "" {
				return ErrInvalidValue
			}
		default:
			return ErrInvalidValue
		}
		fields[k] = s
	}
	if row.Timeout != 0 && extra["timeout"] == nil {
		if row.Timeout < 0 {
			return ErrInvalidValue
		}
		seconds := strconv.FormatInt(int64(row.Timeout/time.Second), 10)
		if nanos := row.Timeout % time.Second; nanos != 0 {
			seconds += "." + strings.TrimRight(strconv.FormatInt(int64(time.Second+nanos), 10)[1:], "0")
		}
		fields["timeout"] = "PT" + seconds + "S"
	}
	return nil
}
