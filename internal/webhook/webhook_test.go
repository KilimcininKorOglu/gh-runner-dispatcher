package webhook

import "testing"

// The vector is the example in GitHub's "Validating webhook deliveries" docs.
func TestVerifyGitHubDocsVector(t *testing.T) {
	secret := []byte("It's a Secret to Everybody")
	body := []byte("Hello, World!")
	good := "sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17"
	if !Verify(secret, body, good) {
		t.Fatal("documented signature rejected")
	}
	bad := map[string]string{
		"other body":     "sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e18",
		"no prefix":      "757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17",
		"sha1 prefix":    "sha1=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17",
		"empty":          "",
		"not hex":        "sha256=zz",
		"truncated hash": "sha256=757107ea0eb2509f",
	}
	for name, sig := range bad {
		if Verify(secret, body, sig) {
			t.Errorf("%s: forged signature accepted", name)
		}
	}
	if Verify(nil, body, good) {
		t.Error("empty secret accepted a signature")
	}
}

func TestParseOnlyQueuedWorkflowJob(t *testing.T) {
	queued := []byte(`{"action":"queued","workflow_job":{"id":11,"run_id":22,"labels":["gh-runner"]},
		"repository":{"full_name":"octo/app","owner":{"login":"octo"}},"installation":{"id":33}}`)
	job, labels, ok, err := Parse("workflow_job", queued)
	if err != nil || !ok {
		t.Fatalf("queued job: ok=%v err=%v", ok, err)
	}
	want := Job{ID: 11, RunID: 22, InstallationID: 33, Repo: "octo/app", Owner: "octo"}
	if job != want || len(labels) != 1 || labels[0] != "gh-runner" {
		t.Fatalf("got %+v %v, want %+v [gh-runner]", job, labels, want)
	}
}

func TestParseIgnoresOtherDeliveries(t *testing.T) {
	queued := []byte(`{"action":"queued","workflow_job":{"id":11}}`)
	inProgress := []byte(`{"action":"in_progress","workflow_job":{"id":11}}`)
	if _, _, ok, err := Parse("workflow_job", inProgress); ok || err != nil {
		t.Errorf("in_progress: ok=%v err=%v, want ignored", ok, err)
	}
	if _, _, ok, err := Parse("push", queued); ok || err != nil {
		t.Errorf("push event: ok=%v err=%v, want ignored", ok, err)
	}
	if _, _, _, err := Parse("workflow_job", []byte("{")); err == nil {
		t.Error("broken JSON accepted")
	}
}

func TestMatchLabelServesOnlyASingleKnownLabel(t *testing.T) {
	served := map[string]string{"gh-runner": "img"}
	if l, ok := MatchLabel([]string{"gh-runner"}, served); !ok || l != "gh-runner" {
		t.Fatalf("single served label: %q %v", l, ok)
	}
	for _, labels := range [][]string{
		{"ubuntu-latest"},
		{"self-hosted", "gh-runner"},
		{},
		nil,
	} {
		if _, ok := MatchLabel(labels, served); ok {
			t.Errorf("labels %v matched", labels)
		}
	}
}
