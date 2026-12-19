package main

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/steveyegge/beads/internal/httpapi"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
)

func TestOSSEpicCloseBestEffort(t *testing.T) {
	rows := []*types.EpicStatus{{Epic: &types.Issue{ID: "a"}, EligibleForClose: true}, {Epic: &types.Issue{ID: "b"}, EligibleForClose: false}, {Epic: &types.Issue{ID: "c"}, EligibleForClose: true}}
	preview, err := ossCloseEligible(rows, "Done", true, nil)
	if err != nil || len(preview.([]*types.EpicStatus)) != 2 {
		t.Fatal(preview, err)
	}
	var touched []string
	result, err := ossCloseEligible(rows, "Done", false, func(id string) error {
		touched = append(touched, id)
		if id == "a" {
			return fmt.Errorf("refused")
		}
		return nil
	})
	if err != nil || !reflect.DeepEqual(touched, []string{"a", "c"}) || !reflect.DeepEqual(result.(ossEpicClosure).Closed, []string{"c"}) {
		t.Fatal(result, err, touched)
	}
}

type ossWorkflowPrefixStore struct {
	storage.DoltStorage
	settings map[string]string
}

func (s *ossWorkflowPrefixStore) GetConfig(_ context.Context, key string) (string, error) {
	return s.settings[key], nil
}
func (s *ossWorkflowPrefixStore) SetConfig(_ context.Context, key, value string) error {
	s.settings[key] = value
	return nil
}

func TestOSSWorkflowPrefixPreview(t *testing.T) {
	st := &ossWorkflowPrefixStore{settings: map[string]string{"issue_prefix": "bd"}}
	w := ossWorkflow{local: st}
	for _, dry := range []bool{true, false} {
		raw := fmt.Sprintf(`{"mintOnly":true,"newPrefix":"demo-","dryRun":%t}`, dry)
		res, err := w.renamePrefix(context.Background(), "pilot", []byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if res.(*mintOnlyResult).NewPrefix != "demo" {
			t.Fatal(res)
		}
		if dry && len(st.settings) != 1 {
			t.Fatal("preview applied")
		}
	}
	if st.settings["issue_prefix"] != "demo" || st.settings["allowed_prefixes"] != "bd" {
		t.Fatal(st.settings)
	}
}

func TestOSSWorkflowRejectInvalidInputs(t *testing.T) {
	var w ossWorkflow
	for _, tc := range []struct {
		fn   httpapi.OSSWorkflowOp
		args string
	}{
		{w.rename, `{"oldId":"bd-a","newId":"bd-a"}`},
		{w.renamePrefix, `{"newPrefix":"bd","repair":true,"mintOnly":true}`},
		{w.gc, `{"age":"-1h"}`},
		{w.spawn(false), `{"attachType":"wrong"}`},
		{w.spawn(true), `{"variables":["bad"]}`},
		{w.bond, `{"pour":true,"ephemeral":true}`},
	} {
		if _, err := tc.fn(context.Background(), "pilot", []byte(tc.args)); !errors.Is(err, httpapi.ErrOSSWorkflowInput) {
			t.Fatalf("%s: %v", tc.args, err)
		}
	}
}
