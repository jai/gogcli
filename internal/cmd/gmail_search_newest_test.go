package cmd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/api/gmail/v1"
	"google.golang.org/api/option"

	"github.com/openclaw/gogcli/internal/googleapi"
)

func TestGmailNewestSearchPaging(t *testing.T) {
	svc := newestFixtureService(t, func(r *http.Request) (int, string) {
		if !strings.HasSuffix(r.URL.Path, "/messages") || r.URL.Query().Get("q") != "in:inbox" {
			t.Fatalf("unexpected URL: %s", r.URL)
		}
		switch r.URL.Query().Get("pageToken") {
		case "":
			return http.StatusOK, `{"messages":[{"id":"reply-a","threadId":"a"}],"nextPageToken":"p1"}`
		case "p1":
			return http.StatusOK, `{"messages":[{"id":"old-a","threadId":"a"}],"nextPageToken":"p2"}`
		case "p2":
			return http.StatusOK, `{"messages":[{"id":"new-b","threadId":"b"}]}`
		default:
			t.Fatalf("unexpected cursor: %s", r.URL)
			return 0, ""
		}
	})
	first, selected, page, err := newestMatchingThreads(context.Background(), svc, "me@example.com", "in:inbox", "", 1, false)
	if err != nil || len(first) != 1 || first[0].Id != "a" || selected["a"] != "reply-a" || page == "" {
		t.Fatalf("first=%v selected=%v page=%q err=%v", first, selected, page, err)
	}
	if _, _, _, err = newestMatchingThreads(context.Background(), svc, "other@example.com", "in:inbox", page, 1, false); err == nil {
		t.Fatal("cross-account cursor accepted")
	}
	if _, _, _, err = newestMatchingThreads(context.Background(), svc, "me@example.com", "different", page, 1, false); err == nil {
		t.Fatal("changed query accepted")
	}
	if _, _, _, err = newestMatchingThreads(context.Background(), svc, "me@example.com", "in:inbox", "invalid-token", 1, false); err == nil {
		t.Fatal("malformed cursor accepted")
	}
	all, _, _, err := newestMatchingThreads(t.Context(), svc, "me@example.com", "in:inbox", "", 1, true)
	if err != nil || len(all) != 2 || all[0].Id != "a" || all[1].Id != "b" {
		t.Fatalf("all=%v err=%v", all, err)
	}
	second, selected, last, err := newestMatchingThreads(context.Background(), svc, "me@example.com", "in:inbox", page, 1, false)
	if err != nil || len(second) != 1 || second[0].Id != "b" || selected["b"] != "new-b" || last != "" {
		t.Fatalf("second=%v selected=%v last=%q err=%v", second, selected, last, err)
	}
	second, selected, last, err = newestMatchingThreads(t.Context(), svc, "me@example.com", "in:inbox", page, 1, true)
	if err != nil || len(second) != 1 || second[0].Id != "b" || selected["b"] != "new-b" || last != "" {
		t.Fatalf("resumed all-pages search: threads=%v selected=%v last=%q err=%v", second, selected, last, err)
	}
}

func TestGmailNewestSearchUsesMatchingDate(t *testing.T) {
	svc, cleanup := newGmailServiceForTest(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/messages"):
			io.WriteString(w, `{"messages":[{"id":"matched","threadId":"a"}]}`)
		case strings.HasSuffix(r.URL.Path, "/labels"):
			io.WriteString(w, `{"labels":[]}`)
		case strings.HasSuffix(r.URL.Path, "/threads/a"):
			json.NewEncoder(w).Encode(&gmail.Thread{Id: "a", Messages: []*gmail.Message{
				{Id: "matched", InternalDate: 1000, Payload: &gmail.MessagePart{Headers: []*gmail.MessagePartHeader{{Name: "Date", Value: "Mon, 01 Jan 2024 10:00:00 +0000"}}}},
				{Id: "unmatched", InternalDate: 2000, Payload: &gmail.MessagePart{Headers: []*gmail.MessagePartHeader{{Name: "Date", Value: "Tue, 02 Jan 2024 10:00:00 +0000"}}}},
			}})
		default:
			t.Errorf("unexpected URL %s", r.URL)
			http.NotFound(w, r)
		}
	})
	defer cleanup()
	var output bytes.Buffer
	ctx := withGmailTestService(newCmdRuntimeJSONOutputContext(t, &output, io.Discard), svc)
	if err := runKong(t, &GmailSearchCmd{}, []string{"in:inbox", "--newest", "--max", "1", "--timezone", "UTC"}, ctx, &RootFlags{Account: "me@example.com"}); err != nil {
		t.Fatal(err)
	}
	var result struct {
		Threads []threadItem `json:"threads"`
	}
	if err := json.Unmarshal(output.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Threads) != 1 || result.Threads[0].InternalDateISO != time.Unix(1, 0).UTC().Format(time.RFC3339) {
		t.Fatalf("result: %s", output.String())
	}
}

func TestGmailNewestEmptyScanPreservesContinuation(t *testing.T) {
	calls := 0
	svc := newestFixtureService(t, func(_ *http.Request) (int, string) {
		calls++
		return http.StatusOK, fmt.Sprintf(`{"messages":[{"id":"a","threadId":"a"}],"nextPageToken":"p%d"}`, calls)
	})
	_, _, page, err := newestMatchingThreads(context.Background(), svc, "me@example.com", "in:inbox", "", 1, false)
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	ctx := withGmailTestService(newCmdRuntimeOutputContext(t, &stdout, &stderr), svc)
	if err := runKong(t, &GmailSearchCmd{}, []string{"in:inbox", "--newest", "--ids-only", "--page", page}, ctx, &RootFlags{Account: "me@example.com"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr.String(), newestCursorPrefix) {
		t.Fatalf("lost continuation: %s", stderr.String())
	}
}

func TestGmailNewestLargeCursorFile(t *testing.T) {
	binding := newestSearchCursor{Page: "next"}
	// Get the same account/query binding used by the search helper.
	svc := newestFixtureService(t, func(r *http.Request) (int, string) {
		if r.URL.Query().Get("pageToken") == "" {
			return http.StatusOK, `{"messages":[{"id":"new","threadId":"new"}],"nextPageToken":"next"}`
		}
		return http.StatusOK, `{"messages":[{"id":"new","threadId":"new"}]}`
	})
	_, _, token, err := newestMatchingThreads(context.Background(), svc, "me@example.com", "in:inbox", "", 1, false)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(token, newestCursorPrefix))
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &binding); err != nil {
		t.Fatal(err)
	}
	binding.Seen = make([]string, 5500)
	for i := range binding.Seen {
		binding.Seen[i] = fmt.Sprintf("%016x", i)
	}
	raw, err = json.Marshal(binding)
	if err != nil {
		t.Fatal(err)
	}
	token = newestCursorPrefix + base64.RawURLEncoding.EncodeToString(raw)
	if len(token) <= 128*1024 {
		t.Fatal("fixture must exceed a Linux argument")
	}
	path := filepath.Join(t.TempDir(), "cursor")
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	ctx := withGmailTestService(newCmdRuntimeJSONOutputContext(t, &output, io.Discard), svc)
	if err := runKong(t, &GmailSearchCmd{}, []string{"in:inbox", "--newest", "--ids-only", "--page-file", path}, ctx, &RootFlags{Account: "me@example.com"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), `"id": "new"`) {
		t.Fatalf("result: %s", output.String())
	}
}

func TestGmailNewestPageFileBounds(t *testing.T) {
	for _, tc := range []struct{ name, content string }{
		{"empty", " \n"},
		{"oversized", strings.Repeat("x", newestMaxCursorBytes+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cursor")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := readNewestPageFile(path); err == nil {
				t.Fatal("invalid cursor file accepted")
			}
		})
	}
	for _, args := range [][]string{{"in:inbox", "--page-file", "cursor"}, {"in:inbox", "--newest", "--page", "token", "--page-file", "cursor"}} {
		ctx := newCmdRuntimeOutputContext(t, io.Discard, io.Discard)
		if err := runKong(t, &GmailSearchCmd{}, args, ctx, &RootFlags{}); err == nil || !strings.Contains(err.Error(), "--page-file requires") {
			t.Fatalf("args=%v err=%v", args, err)
		}
	}
}

func newestFixtureService(t *testing.T, reply func(*http.Request) (int, string)) *gmail.Service {
	t.Helper()
	client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		status, body := reply(req)
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}
	svc, err := gmail.NewService(t.Context(), option.WithHTTPClient(client))
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func TestGmailNewestAllAllocationBound(t *testing.T) {
	const pages = 1400
	calls := 0
	svc := newestFixtureService(t, func(req *http.Request) (int, string) {
		if got := req.URL.Query().Get("maxResults"); got != "1" {
			t.Fatalf("provider maxResults=%q, want 1", got)
		}
		if calls > 0 && req.URL.Query().Get("pageToken") != strconv.Itoa(calls) {
			t.Fatalf("unexpected page token: %v", req.URL)
		}
		calls++
		next := strconv.Itoa(calls)
		if calls == pages {
			next = ""
		}
		return http.StatusOK, fmt.Sprintf(`{"messages":[{"id":"msg","threadId":"%016x"}],"nextPageToken":%q}`, calls, next)
	})
	var stdout bytes.Buffer
	ctx := withGmailTestService(newCmdRuntimeJSONOutputContext(t, &stdout, io.Discard), svc)
	cmd := GmailSearchCmd{Newest: true, All: true, IDsOnly: true, Max: 1, Query: []string{"in:inbox"}}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err := cmd.Run(ctx, &RootFlags{Account: "user@example.com"})
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Threads       []threadItem
		NextPageToken string
	}
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if calls != pages || len(result.Threads) != pages || result.NextPageToken != "" {
		t.Fatalf("calls=%d threads=%d cursor bytes=%d", calls, len(result.Threads), len(result.NextPageToken))
	}
	// This generous ceiling distinguishes linear scan/output allocations from
	// building and recording a growing serialized cursor on every page.
	const budget = 48 * 1024 * 1024
	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("%d pages allocated %d bytes (budget %d)", pages, allocated, budget)
	if allocated > budget {
		t.Fatal("all-pages search exceeded its allocation budget")
	}
}

func TestGmailNewestAllDetectsProviderTokenCycle(t *testing.T) {
	calls := 0
	svc := newestFixtureService(t, func(req *http.Request) (int, string) {
		calls++
		if calls > 12 {
			return http.StatusBadRequest, `{"error":{"message":"fixture exhausted"}}`
		}
		next := "one"
		if req.URL.Query().Get("pageToken") == next {
			next = "two"
		}
		return http.StatusOK, fmt.Sprintf(`{"messages":[{"id":"msg","threadId":"%016x"}],"nextPageToken":%q}`, calls, next)
	})
	ctx := withGmailTestService(newCmdRuntimeJSONOutputContext(t, io.Discard, io.Discard), svc)
	cmd := GmailSearchCmd{Newest: true, All: true, IDsOnly: true, Max: 1, Query: []string{"in:inbox"}}
	err := cmd.Run(ctx, &RootFlags{Account: "user@example.com"})
	if err == nil || !strings.Contains(err.Error(), "repeated a message page token") {
		t.Fatalf("expected provider token-loop error after %d calls, got %v", calls, err)
	}
}

func TestGmailNewestAuthLabelDoesNotIdentifyMailbox(t *testing.T) {
	t.Setenv("GOG_ACCOUNT", "")
	for _, mode := range []string{"direct token", "ADC", "API base"} {
		t.Run(mode, func(t *testing.T) {
			flags := &RootFlags{}
			var output bytes.Buffer
			ctx := newCmdRuntimeJSONOutputContext(t, &output, io.Discard)
			switch mode {
			case "direct token":
				flags.AccessToken = "first-fixture"
			case "ADC":
				flags.authMode = googleapi.AuthModeADC
				flags.Account = "shared-label@example.com"
			case "API base":
				flags.Account = "shared-label@example.com"
				var err error
				ctx, err = googleapi.WithAPIBaseURL(ctx, "https://fixture.invalid")
				if err != nil {
					t.Fatal(err)
				}
			}
			mailbox, status := "first@example.com", http.StatusOK
			profiles, listed := 0, 0
			svc := newestFixtureService(t, func(req *http.Request) (int, string) {
				switch {
				case strings.HasSuffix(req.URL.Path, "/profile"):
					profiles++
					if status != http.StatusOK {
						return status, `{"error":{"message":"fixture unavailable"}}`
					}
					return status, fmt.Sprintf(`{"emailAddress":%q}`, mailbox)
				case strings.HasSuffix(req.URL.Path, "/messages"):
					listed++
					if req.URL.Query().Get("pageToken") == "" {
						return http.StatusOK, `{"messages":[{"id":"message-a","threadId":"thread-a"}],"nextPageToken":"next"}`
					}
					return http.StatusOK, `{"messages":[{"id":"message-b","threadId":"thread-b"}]}`
				default:
					t.Fatalf("unexpected request: %v", req.URL)
					return 0, ""
				}
			})
			ctx = withGmailTestService(ctx, svc)
			cmd := GmailSearchCmd{Newest: true, IDsOnly: true, Max: 1, Query: []string{"in:inbox"}}
			if err := cmd.Run(ctx, flags); err != nil {
				t.Fatal(err)
			}
			var first struct{ NextPageToken string }
			if err := json.Unmarshal(output.Bytes(), &first); err != nil || first.NextPageToken == "" {
				t.Fatalf("first page did not return a cursor: %v", err)
			}
			cmd.Page = first.NextPageToken
			if mode == "direct token" {
				flags.AccessToken = "second-fixture"
			}
			mailbox = "second@example.com"
			if err := cmd.Run(ctx, flags); err == nil || !strings.Contains(err.Error(), "does not match") || listed != 1 {
				t.Fatalf("cross-mailbox cursor was forwarded: calls=%d err=%v", listed, err)
			}
			mailbox = "FIRST@example.com"
			if err := cmd.Run(ctx, flags); err != nil || listed != 2 {
				t.Fatalf("same mailbox could not resume: calls=%d err=%v", listed, err)
			}
			mailbox = ""
			if err := cmd.Run(ctx, flags); err == nil || !strings.Contains(err.Error(), "mailbox identity") || listed != 2 {
				t.Fatalf("missing mailbox identity accepted: calls=%d err=%v", listed, err)
			}
			status = http.StatusForbidden
			if err := cmd.Run(ctx, flags); err == nil || !strings.Contains(err.Error(), "mailbox identity") || listed != 2 {
				t.Fatalf("unavailable profile accepted: calls=%d err=%v", listed, err)
			}
			if profiles != 5 {
				t.Fatalf("profile lookups=%d, want 5", profiles)
			}
			cmd.All, cmd.Page = true, ""
			// A scan that neither consumes nor emits a cursor needs no profile.
			if err := cmd.Run(ctx, flags); err != nil || profiles != 5 || listed != 4 {
				t.Fatalf("all-pages without a cursor required identity: profiles=%d calls=%d err=%v", profiles, listed, err)
			}
		})
	}
}
