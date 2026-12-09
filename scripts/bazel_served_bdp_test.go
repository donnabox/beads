package scripts_test

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// bazel.yml's bazel-served-bdp job: the served test tiers a second time, over
// BDP. The served tiers read BEADS_TEST_PROTOCOL (engdocs/design/bdp.md):
// unset they run over the v0 routes, which is what bazel-embedded and the
// dolt-server tier run; "bdp" makes each test's server serve `--protocol
// both` and its client connect to /v-bdp. Until this job nothing in CI set
// it, so the BDP route's only runs were a developer's.
const (
	bazelServedBDPConfig   = "served-bdp"
	bazelServedBDPTestStep = "bazel test --config=" + bazelServedBDPConfig
	bazelServedBDPProtocol = "--test_env=BEADS_TEST_PROTOCOL=bdp"
	// bazel-embedded's per-run timings artifact, which the served targets'
	// pinned shard manifests are sized from
	// (tools/bazel/fetch_served_testxml.sh).
	bazelServedTimingsArtifact = "bazel-embedded-served-testxml"
)

// bazelServedBDPTargets: the four served targets, in the order the job's
// step names them. TestBazelServedBDPRunsEveryServedTarget holds the list to
// the BUILD files.
var bazelServedBDPTargets = []string{
	"//backend/http:http_served_test",
	"//backend/http/corpus:corpus_served_test",
	"//internal/httpclient:httpclient_served_test",
	"//internal/httpclient:httpclient_served_provider_test",
}

// bazelServedBDPRCLines: --config=served-bdp, whole and in order. It is
// --config=embedded's lines (bazelEmbeddedRCLines) with three differences, so
// the two cannot drift apart: the tag filter widened to admit the one
// dolt-server target, test.log added to the downloads (the failure artifact;
// --config=doltserver's regex), and the protocol switch after the config's
// other test env.
func bazelServedBDPRCLines() []string {
	var lines []string
	for _, line := range bazelEmbeddedRCLines {
		flag := strings.TrimPrefix(line, "test:embedded ")
		switch flag {
		case "--test_tag_filters=embedded":
			flag = "--test_tag_filters=embedded,dolt-server"
		case `--remote_download_regex=.*/test\.xml$`:
			flag = `--remote_download_regex=.*/test\.(log|xml)$`
		}
		lines = append(lines, "test:"+bazelServedBDPConfig+" "+flag)
		if flag == "--test_env=GO_TEST_WRAP_TESTV=1" {
			lines = append(lines, "test:"+bazelServedBDPConfig+" "+bazelServedBDPProtocol)
		}
	}
	return lines
}

// bazelServedBDPCensusReportsOnly: while the lane is advisory its skip census
// only reports (TestBazelServedBDPCensusReportsOnlyWhileAdvisory).
func bazelServedBDPCensusReportsOnly() bool {
	return bazelFlagGatedLanes[bazelServedBDPJobName].want != "true"
}

// servedTestTargetRe matches a test rule's name attribute that names a served
// tier target.
var servedTestTargetRe = regexp.MustCompile(`(?m)^\s*name = "([a-z0-9_]*served[a-z0-9_]*_test)",$`)

func TestBazelServedBDPJob(t *testing.T) {
	workflow := readCIWorkflow(t, bazelWorkflowName)
	job := workflow.job(t, bazelServedBDPJobName)
	if !job.ContinueOnError {
		t.Errorf("%s lacks job-level continue-on-error; while advisory its failure must not fail the call", bazelServedBDPJobName)
	}
	step := job.step(t, bazelServedBDPTestStep)
	if step.ID != "test" || step.If != "" || step.TimeoutMinutes == 0 || step.TimeoutMinutes >= job.TimeoutMinutes {
		t.Errorf("%s step %q: id=%q if=%q timeout-minutes=%d; want id test, no if, a timeout below the job's %d",
			bazelServedBDPJobName, step.Name, step.ID, step.If, step.TimeoutMinutes, job.TimeoutMinutes)
	}
	// The config carries the protocol switch and the selection; the step
	// names the four targets and nothing else. A flag here that changes
	// either would make the run something other than the v0 lanes' targets
	// over BDP.
	cmd := regexp.MustCompile(`\s*\\\n\s*`).ReplaceAllString(step.Run, " ")
	wantCmd := "bazel test --config=" + bazelServedBDPConfig + " " + bazelFreshArg + " " + strings.Join(bazelServedBDPTargets, " ") +
		` --build_event_json_file="$RUNNER_TEMP/bazel-bep.json"`
	if !strings.Contains(cmd, wantCmd) || !strings.Contains(step.Run, "set -o pipefail") || strings.Count(step.Run, "bazel test ") != 2 {
		t.Errorf("%s step %q does not run exactly %q (and echo its exit status once):\n%s", bazelServedBDPJobName, step.Name, wantCmd, step.Run)
	}
	for _, flag := range []string{"--test_env", "--test_tag_filters", "--test_filter", "--test_arg", "--config=remote-exec", "//..."} {
		if strings.Contains(step.Run, flag) {
			t.Errorf("%s step %q passes %s; the selection and the test env are --config=%s's and the step's four targets", bazelServedBDPJobName, step.Name, flag, bazelServedBDPConfig)
		}
	}
	assertTestStepKeepsExitStatus(t, step)
	if logs := job.step(t, "Upload test logs"); logs.If != "${{ failure() && steps.test.outcome != 'skipped' }}" || logs.With["name"] != bazelServedBDPJobName+"-testlogs" {
		t.Errorf("test-log upload: if=%q name=%q", logs.If, logs.With["name"])
	}
	// The same step the Dolt-tier lanes run: a target or shard whose
	// test.xml lists no test fails the job.
	checks := 0
	for _, s := range job.Steps {
		if strings.Contains(s.Run, "check_testcases.py") {
			checks++
			if s.ContinueOnError != nil && s.ContinueOnError != false {
				t.Errorf("%s step %q: continue-on-error=%v", bazelServedBDPJobName, s.Name, s.ContinueOnError)
			}
		}
	}
	if checks != 1 {
		t.Errorf("%s has %d check_testcases.py steps, want 1", bazelServedBDPJobName, checks)
	}

	// .bazelrc: exactly these lines.
	var got []string
	for _, line := range strings.Split(readPolicyFile(t, bazelPolicyRoot(t), ".bazelrc"), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "test:"+bazelServedBDPConfig+" ") || strings.HasPrefix(strings.TrimSpace(line), "build:"+bazelServedBDPConfig+" ") {
			got = append(got, strings.TrimSpace(line))
		}
	}
	if want := bazelServedBDPRCLines(); !slices.Equal(got, want) || len(want) != len(bazelEmbeddedRCLines)+1 {
		t.Errorf(".bazelrc --config=%s lines:\n%s\nwant --config=embedded's with the tag filter, the download regex and the protocol switch:\n%s",
			bazelServedBDPConfig, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// Nothing else may set the protocol: a lane that ran over BDP by
	// accident would stop running over v0.
	rc := readPolicyFile(t, bazelPolicyRoot(t), ".bazelrc")
	for _, line := range strings.Split(rc, "\n") {
		line = strings.TrimSpace(line)
		if strings.Contains(line, "BEADS_TEST_PROTOCOL") && !strings.HasPrefix(line, "#") && line != "test:"+bazelServedBDPConfig+" "+bazelServedBDPProtocol {
			t.Errorf(".bazelrc %q sets BEADS_TEST_PROTOCOL outside --config=%s", line, bazelServedBDPConfig)
		}
	}
	for name, other := range workflow.Jobs {
		for _, s := range other.Steps {
			if strings.Contains(s.Run, "--config="+bazelServedBDPConfig) && name != bazelServedBDPJobName {
				t.Errorf("%s step %q runs --config=%s; only %s does", name, s.Name, bazelServedBDPConfig, bazelServedBDPJobName)
			}
			if _, ok := s.Env["BEADS_TEST_PROTOCOL"]; ok || strings.Contains(s.Run, "BEADS_TEST_PROTOCOL") {
				t.Errorf("%s step %q sets BEADS_TEST_PROTOCOL; --config=%s is the only switch", name, s.Name, bazelServedBDPConfig)
			}
		}
	}
}

// TestBazelServedBDPRunsEveryServedTarget: the job names its targets, so a
// served target added to a BUILD file would run over v0 only and nothing
// would say so. Every test rule whose name says served is in the job's list,
// and every listed target exists, in one of the two tiers the config's tag
// filter admits.
func TestBazelServedBDPRunsEveryServedTarget(t *testing.T) {
	root := sourceRepoRoot(t)
	pkgs, err := bazelPackagesUnder(root, ".")
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	var found []string
	for _, pkg := range pkgs {
		rel := filepath.ToSlash(filepath.Join(pkg, "BUILD.bazel"))
		build := readPolicyFile(t, root, rel)
		for _, m := range servedTestTargetRe.FindAllStringSubmatch(build, -1) {
			label := "//" + filepath.ToSlash(pkg) + ":" + m[1]
			found = append(found, label)
			rule := bazelRuleBlock(build, m[1])
			if !strings.Contains(rule, `tags = ["embedded"],`) && !strings.Contains(rule, `tags = ["dolt-server"],`) {
				t.Errorf("%s is tagged neither embedded nor dolt-server, so --config=%s's tag filter drops it", label, bazelServedBDPConfig)
			}
		}
	}
	want := slices.Clone(bazelServedBDPTargets)
	slices.Sort(want)
	slices.Sort(found)
	if !slices.Equal(found, want) {
		t.Errorf("served test targets in BUILD files = %v, but %s runs %v: add the new target to the job's step and to bazelServedBDPTargets", found, bazelServedBDPJobName, want)
	}
}

// TestBazelServedBDPUploadsNoShardTimings: the pinned shard manifests of the
// served targets (backend/http/served_pinned_shards.txt and its siblings) are
// regenerated from bazel-embedded's bazel-embedded-served-testxml artifacts,
// the v0 run's durations. The BDP run writes its test.xml under the same
// bazel-testlogs paths, so an upload of them under that name would mix the
// two routes' durations into the next regeneration.
func TestBazelServedBDPUploadsNoShardTimings(t *testing.T) {
	workflow := readCIWorkflow(t, bazelWorkflowName)
	var uploaders []string
	for name, job := range workflow.Jobs {
		for _, s := range job.Steps {
			if s.With["name"] == bazelServedTimingsArtifact {
				uploaders = append(uploaders, name)
			}
		}
	}
	if !slices.Equal(uploaders, []string{bazelEmbedJobName}) {
		t.Errorf("jobs uploading %s = %v, want only %s", bazelServedTimingsArtifact, uploaders, bazelEmbedJobName)
	}
	for _, s := range workflow.job(t, bazelServedBDPJobName).Steps {
		if s.Name == bazelServedTimingsStepName {
			t.Errorf("%s has a %q step; its timings are the BDP route's", bazelServedBDPJobName, s.Name)
		}
		if !strings.HasPrefix(s.Uses, "actions/upload-artifact@") {
			continue
		}
		if name := s.With["name"]; !strings.Contains(name, bazelServedBDPConfig) {
			t.Errorf("%s step %q uploads %q; every artifact of this job carries %q in its name", bazelServedBDPJobName, s.Name, name, bazelServedBDPConfig)
		}
	}
}

// TestBazelServedBDPCensusReportsOnlyWhileAdvisory: tools/bazel/skip_census.txt
// holds one line per target and test, and the served targets' lines are what
// they skip over v0. Over BDP the set differs (a BDP-only park skips, and a
// v0-only one runs), so the advisory lane prints the differences instead of
// failing on them. That is acceptable only while nothing requires the lane:
// once pr.yml's BAZEL_SERVED_BDP_REQUIRED is "true" the census must gate here
// as in every Dolt-tier lane, which needs the BDP skips recorded first.
func TestBazelServedBDPCensusReportsOnlyWhileAdvisory(t *testing.T) {
	job := readCIWorkflow(t, bazelWorkflowName).job(t, bazelServedBDPJobName)
	gating := `python3 tools/bazel/check_testcases.py --bep "$RUNNER_TEMP/bazel-bep.json" ` + bazelSkipCensusArg
	for _, s := range job.Steps {
		if !strings.Contains(s.Run, "check_testcases.py") {
			continue
		}
		expr, has := s.Env[bazelSkipCensusReportEnv]
		if bazelServedBDPCensusReportsOnly() {
			if want := gating + " " + bazelSkipCensusReportArg; strings.TrimSpace(s.Run) != want || expr != "true" {
				t.Errorf("%s step %q: run %q, %s=%q; want %q with %s 'true' while %s is advisory",
					bazelServedBDPJobName, s.Name, s.Run, bazelSkipCensusReportEnv, expr, want, bazelSkipCensusReportEnv, bazelServedBDPJobName)
			}
			continue
		}
		if strings.TrimSpace(s.Run) != gating || has {
			t.Errorf("%s step %q: run %q, %s set %v; %s is \"true\", so the skip census must gate: record the BDP run's skips, then drop the report-only switch",
				bazelServedBDPJobName, s.Name, s.Run, bazelSkipCensusReportEnv, has, bazelFlagGatedLanes[bazelServedBDPJobName].flag)
		}
	}
}
