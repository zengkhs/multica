package vcs

import (
	"testing"
)

func TestRdcloudParseCloudEventBatch(t *testing.T) {
	body := []byte(`[
		{
			"id": "1-1",
			"source": "code",
			"specversion": "1.0",
			"type": "code.notify.merge-request-created",
			"time": "2026-05-11T09:12:28Z",
			"data": {
				"id": 1895,
				"repoFullName": "zzzhhw/iotc",
				"title": "Fix login MUL-1",
				"description": "Closes MUL-1",
				"resourceBranchName": "fix/login",
				"targetBranchName": "master",
				"resourceCommitId": "abc123",
				"mergeRequestStatus": 1,
				"mergeRequestResult": 0,
				"createTime": "2026-05-11 17:12:28",
				"updateTime": "2026-05-11 17:20:00",
				"createUserName": "zhang",
				"webUrl": "https://code.srdcloud.cn/zzzhhw/iotc/merge_requests/1895"
			}
		},
		{
			"id": "1-2",
			"source": "code",
			"specversion": "1.0",
			"type": "code.notify.merge-request-updated",
			"data": {
				"op": "u",
				"after": {
					"id": 1895,
					"repoFullName": "zzzhhw/iotc",
					"title": "Fix login MUL-1",
					"resourceBranchName": "fix/login",
					"resourceCommitId": "abc123",
					"mergeRequestStatus": 6,
					"mergeRequestResult": 1,
					"createTime": "2026-05-11 17:12:28",
					"updateTime": "2026-05-12 10:00:00"
				}
			}
		},
		{
			"id": "1-3",
			"source": "code",
			"specversion": "1.0",
			"type": "code.notify.pipeline-finished",
			"data": {
				"sha": "abc123",
				"status": "success",
				"pipelineName": "build",
				"url": "https://ci.srdcloud.cn/build/7",
				"finishedAt": "2026-05-11T09:30:00Z"
			}
		},
		{
			"id": "1-4",
			"source": "code",
			"specversion": "1.0",
			"type": "code.notify.ref-updated",
			"data": {
				"type": "ref-updated",
				"refupdate": {"newRev": "f526bc", "project": "pThroughTest/spThroughTest02/ruby2", "refname": "refs/heads/main"}
			}
		},
		{
			"id": "1-5",
			"source": "custom",
			"specversion": "1.0",
			"type": "custom.event",
			"data": {
				"object_attributes": {
					"iid": 77,
					"title": "GitLab-shaped MR",
					"description": "Closes MUL-2",
					"state": "opened",
					"action": "open",
					"source_branch": "feat/gl",
					"url": "https://code.srdcloud.cn/zzzhhw/oms/merge_requests/77",
					"has_conflicts": true,
					"last_commit": {"id": "glsha"},
					"created_at": "2026-05-11T09:00:00Z",
					"updated_at": "2026-05-11T09:05:00Z"
				},
				"project": {"path_with_namespace": "zzzhhw/oms"},
				"user": {"username": "li"}
			}
		}
	]`)

	events, err := rdcloudProvider{}.ParseCloudEventBatch(body)
	if err != nil {
		t.Fatalf("ParseCloudEventBatch: %v", err)
	}
	if len(events) != 5 {
		t.Fatalf("events = %d, want 5", len(events))
	}

	// 1. Flat 研发云 MR row, opened.
	pr := events[0].PullRequest
	if pr == nil {
		t.Fatal("event 0: expected a pull request event")
	}
	if pr.RepoOwner != "zzzhhw" || pr.RepoName != "iotc" || pr.Number != 1895 {
		t.Errorf("event 0 identity = %s/%s#%d", pr.RepoOwner, pr.RepoName, pr.Number)
	}
	if pr.Title != "Fix login MUL-1" || pr.Body != "Closes MUL-1" || pr.Branch != "fix/login" || pr.HeadSHA != "abc123" {
		t.Errorf("event 0 fields = %+v", pr)
	}
	if pr.State != "open" || pr.Action != "opened" {
		t.Errorf("event 0 state/action = %q/%q, want open/opened", pr.State, pr.Action)
	}
	if pr.AuthorLogin != "zhang" {
		t.Errorf("event 0 author = %q, want zhang", pr.AuthorLogin)
	}
	if pr.MergeableState != "mergeable" {
		t.Errorf("event 0 mergeable = %q, want mergeable", pr.MergeableState)
	}
	if pr.HTMLURL != "https://code.srdcloud.cn/zzzhhw/iotc/merge_requests/1895" {
		t.Errorf("event 0 html url = %q", pr.HTMLURL)
	}
	// "2026-05-11 17:12:28" is platform local time (UTC+8).
	if pr.CreatedAt != "2026-05-11T09:12:28Z" || pr.UpdatedAt != "2026-05-11T09:20:00Z" {
		t.Errorf("event 0 times = %q / %q", pr.CreatedAt, pr.UpdatedAt)
	}

	// 2. Debezium-style {op, after} wrapper around a merged MR.
	merged := events[1].PullRequest
	if merged == nil {
		t.Fatal("event 1: expected a pull request event")
	}
	if merged.State != "merged" || merged.Action != "merge" {
		t.Errorf("event 1 state/action = %q/%q, want merged/merge", merged.State, merged.Action)
	}
	if merged.MergedAt == "" {
		t.Error("event 1: merged PR should carry merged_at")
	}

	// 3. Flat pipeline event.
	ci := events[2].CIStatus
	if ci == nil {
		t.Fatal("event 2: expected a CI status event")
	}
	if ci.SHA != "abc123" || ci.State != "passed" || ci.Context != "build" || ci.TargetURL != "https://ci.srdcloud.cn/build/7" {
		t.Errorf("event 2 CI = %+v", ci)
	}
	if ci.UpdatedAt != "2026-05-11T09:30:00Z" {
		t.Errorf("event 2 updated_at = %q", ci.UpdatedAt)
	}

	// 4. Unmodelled ref-updated event is acknowledged with no payload.
	if events[3].PullRequest != nil || events[3].CIStatus != nil {
		t.Errorf("event 3 should be ignored, got %+v", events[3])
	}

	// 5. Unknown type falls back to payload sniffing; GitLab-shaped MR maps.
	gl := events[4].PullRequest
	if gl == nil {
		t.Fatal("event 4: expected shape sniffing to find a pull request event")
	}
	if gl.RepoOwner != "zzzhhw" || gl.RepoName != "oms" || gl.Number != 77 {
		t.Errorf("event 4 identity = %s/%s#%d", gl.RepoOwner, gl.RepoName, gl.Number)
	}
	if gl.State != "open" || gl.MergeableState != "conflicting" {
		t.Errorf("event 4 state/mergeable = %q/%q, want open/conflicting", gl.State, gl.MergeableState)
	}
	if gl.AuthorLogin != "li" || gl.HeadSHA != "glsha" {
		t.Errorf("event 4 author/head = %q/%q", gl.AuthorLogin, gl.HeadSHA)
	}
}

func TestRdcloudParseCloudEventBatchStateMapping(t *testing.T) {
	body := []byte(`[
		{"id":"c1","source":"code","specversion":"1.0","type":"code.notify.mr-updated","data":{
			"id":10,"repoFullName":"a/b","title":"Conflict MR","resourceBranchName":"x",
			"mergeRequestStatus":5,"mergeRequestResult":0,"updateTime":"2026-05-11 17:00:00"}},
		{"id":"c2","source":"code","specversion":"1.0","type":"code.notify.mr-updated","data":{
			"id":11,"repoFullName":"a/b","title":"Closed MR","resourceBranchName":"y",
			"mergeRequestStatus":2,"mergeRequestResult":2}},
		{"id":"c3","source":"code","specversion":"1.0","type":"code.notify.mr-updated","data":{
			"id":12,"repoFullName":"a/b","title":"Draft: WIP MR","resourceBranchName":"z",
			"mergeRequestStatus":0,"mergeRequestResult":0}},
		{"id":"c4","source":"code","specversion":"1.0","type":"code.notify.mr-updated","data":{
			"id":13,"repoFullName":"a/b","title":"Status as string","resourceBranchName":"w",
			"mergeRequestStatus":"6","mergeRequestResult":"1"}}
	]`)
	events, err := rdcloudProvider{}.ParseCloudEventBatch(body)
	if err != nil {
		t.Fatalf("ParseCloudEventBatch: %v", err)
	}
	if len(events) != 4 {
		t.Fatalf("events = %d, want 4", len(events))
	}
	conflict := events[0].PullRequest
	if conflict == nil || conflict.State != "open" || conflict.MergeableState != "conflicting" {
		t.Errorf("conflict event = %+v, want open/conflicting", conflict)
	}
	closed := events[1].PullRequest
	if closed == nil || closed.State != "closed" || closed.Action != "close" {
		t.Errorf("closed event = %+v, want closed/close", closed)
	}
	draft := events[2].PullRequest
	if draft == nil || draft.State != "draft" {
		t.Errorf("draft event = %+v, want draft", draft)
	}
	asString := events[3].PullRequest
	if asString == nil || asString.State != "merged" {
		t.Errorf("numeric-string event = %+v, want merged", asString)
	}
}

func TestRdcloudParseCloudEventBatchProbeAndInvalid(t *testing.T) {
	events, err := rdcloudProvider{}.ParseCloudEventBatch([]byte(`[]`))
	if err != nil {
		t.Fatalf("empty batch should parse: %v", err)
	}
	if len(events) != 0 {
		t.Errorf("empty batch events = %d, want 0", len(events))
	}
	if _, err := (rdcloudProvider{}).ParseCloudEventBatch([]byte(`{"not":"a batch"}`)); err == nil {
		t.Error("object body must be rejected (not a CloudEvents batch)")
	}
	if _, err := (rdcloudProvider{}).ParseCloudEventBatch([]byte(`   `)); err == nil {
		t.Error("blank body must be rejected")
	}
}

func TestRdcloudParseCloudEventBatchSkipsPoisonEvent(t *testing.T) {
	// Event 0 has unparseable data; event 1 is valid. The batch must still
	// deliver event 1.
	body := []byte(`[
		{"id":"p0","source":"code","specversion":"1.0","type":"code.notify.mr-updated","data":"not-an-object"},
		{"id":"p1","source":"code","specversion":"1.0","type":"code.notify.mr-updated","data":{
			"id":21,"repoFullName":"a/b","title":"Valid","resourceBranchName":"v",
			"mergeRequestStatus":1,"mergeRequestResult":0}}
	]`)
	events, err := rdcloudProvider{}.ParseCloudEventBatch(body)
	if err != nil {
		t.Fatalf("ParseCloudEventBatch: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("events = %d, want 2", len(events))
	}
	if events[0].PullRequest != nil || events[0].CIStatus != nil {
		t.Errorf("poison event should carry no payload, got %+v", events[0])
	}
	if events[1].PullRequest == nil || events[1].PullRequest.Number != 21 {
		t.Errorf("valid event lost: %+v", events[1])
	}
}

// TestRdcloudParseCloudEventBatchVendorExtensions verifies the envelope fields
// defined by the vendor's cloud-event-sink SDK (GenericSrdCloudEventMessage):
// specversion is lowercase on the wire, plus the private cursor and
// previouseventtypes extensions.
func TestRdcloudParseCloudEventBatchVendorExtensions(t *testing.T) {
	body := []byte(`[{
		"specversion":"1.0","id":"ext-1","source":"code","type":"code.notify.other",
		"time":"2026-12-15T14:14:00+08:00","subject":"subj",
		"previouseventtypes":"code.notify.mr-updated","cursor":"cur-42",
		"data":{"kafkaKey":"k","op":"c","sourceTable":"code_merge_request","after":{"id":1}}
	}]`)
	events, err := (rdcloudProvider{}).ParseCloudEventBatch(body)
	if err != nil {
		t.Fatalf("ParseCloudEventBatch: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1", len(events))
	}
	if events[0].Cursor != "cur-42" || events[0].PreviousEventTypes != "code.notify.mr-updated" {
		t.Errorf("extensions = %+v", events[0])
	}
	if events[0].ID != "ext-1" || events[0].Source != "code" || events[0].Time == "" {
		t.Errorf("core fields = %+v", events[0])
	}
}
