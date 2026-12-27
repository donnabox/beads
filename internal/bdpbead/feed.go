package bdpbead

import (
	"encoding/json"
	"errors"
	"time"
)

// Each slot references one actual resource revision at the same sequence
// number, or carries a frame. Frames have no resource identity.
type feedSlot struct {
	seq      int64
	revision string
	frame    json.RawMessage
}

type feedEvent struct {
	Kind, Epoch, At, CallID, Cause, Transaction, OutputFormat string
	Ordinal                                                   int64
	Last                                                      *bool `json:"lastInTransaction"`
	Subject, Operation                                        *struct{ ID, Rev string }
	Outcome                                                   *struct{ Kind string }
}

var errFeed = errors.New("inconsistent journal feed")

// validateFeed checks storage joins and ordering for already schema-checked
// local events. A live snapshot may end inside a call but never inside a
// resource transaction. A new writer must not adopt an unsettled execution.
func validateFeed(epoch string, pos int64, slots []feedSlot, history []Entry, reopening bool) ([]json.RawMessage, error) {
	if epoch == "" || pos != int64(len(slots)) {
		return nil, errFeed
	}
	out := make([]json.RawMessage, 0, len(slots))
	calls := map[string]string{}
	transactions := map[string]bool{}
	// This isolated profile serializes complete invocations. Independent
	// resource batches are allowed only outside the active invocation.
	var transaction, active string
	n := 0
	for i, s := range slots {
		if s.seq != int64(i)+1 || (s.revision == "") == (s.frame == nil) {
			return nil, errFeed
		}
		raw := s.frame
		var row Entry
		if s.revision != "" {
			if n == len(history) || history[n].Rev != s.revision {
				return nil, errFeed
			}
			row = history[n]
			n++
			raw = row.Event
		}
		var e feedEvent
		if json.Unmarshal(raw, &e) != nil || e.Epoch != epoch || e.Ordinal != s.seq {
			return nil, errFeed
		}
		if _, err := time.Parse(time.RFC3339Nano, e.At); err != nil {
			return nil, errFeed
		}
		if s.revision != "" {
			if e.Kind != "created" && e.Kind != "updated" && e.Kind != "deleted" || e.Subject == nil || e.Subject.ID != row.ID || e.Subject.Rev != row.Rev || e.Transaction == "" || e.Last == nil {
				return nil, errFeed
			}
			if e.CallID != active || active != "" && calls[active] != e.Cause {
				return nil, errFeed
			}
			if transaction == "" {
				if transactions[e.Transaction] {
					return nil, errFeed
				}
				transaction = e.Transaction
				transactions[transaction] = true
			}
			if transaction != e.Transaction {
				return nil, errFeed
			}
			if *e.Last {
				transaction = ""
			}
		} else {
			if transaction != "" || e.Transaction != "" || e.Last != nil || e.Subject != nil || e.CallID == "" || e.Cause == "" {
				return nil, errFeed
			}
			switch e.OutputFormat {
			case "json", "jsonl", "sse", "markdown", "page":
			default:
				return nil, errFeed
			}
			switch e.Kind {
			case "call-enter":
				if _, seen := calls[e.CallID]; seen || active != "" || e.Operation == nil || e.Operation.ID == "" || e.Outcome != nil {
					return nil, errFeed
				}
				active = e.CallID
				calls[active] = e.Cause
			case "call-leave":
				if active != e.CallID || calls[active] != e.Cause || e.Operation != nil || e.Outcome == nil {
					return nil, errFeed
				}
				switch e.Outcome.Kind {
				case "success", "failure", "fault", "canceled":
				default:
					return nil, errFeed
				}
				active = ""
			default:
				return nil, errFeed
			}
		}
		out = append(out, raw)
	}
	if n != len(history) || transaction != "" {
		return nil, errFeed
	}
	if reopening && active != "" {
		return nil, errFeed
	}
	return out, nil
}
