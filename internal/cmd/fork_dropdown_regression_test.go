package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/api/docs/v1"

	"github.com/openclaw/gogcli/internal/docsbatch"
)

func TestForkDropdownOneRevision(t *testing.T) {
	doc := docsDropdownTestDoc()
	reads := 0
	var written docs.BatchUpdateDocumentRequest
	service, cleanup := newDocsServiceForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			reads++
			snapshot := *doc
			snapshot.RevisionId = fmt.Sprintf("rev%d", reads)
			if reads > 1 {
				// This later revision has different selection semantics. A write must
				// never combine the earlier definition with this placement snapshot.
				data, _ := json.Marshal(doc)
				_ = json.Unmarshal(data, &snapshot)
				snapshot.RevisionId = fmt.Sprintf("rev%d", reads)
				defs := snapshot.Tabs[0].DocumentTab.DropdownDefinitions
				old := defs["kix.status"]
				old.DropdownDefinitionProperties.Title = "Other"
				defs["kix.status"] = old
				defs["kix.new"] = docs.DropdownDefinition{DropdownDefinitionId: "kix.new", DropdownDefinitionProperties: &docs.DropdownDefinitionProperties{Title: "Status", Options: []*docs.DropdownOption{{OptionId: "dropdownItem.new", DisplayValue: "💡 Proposed"}}}}
			}
			_ = json.NewEncoder(w).Encode(snapshot)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&written); err != nil {
			t.Error(err)
		}
		_, _ = io.WriteString(w, `{"documentId":"doc1"}`)
	}))
	defer cleanup()
	ctx := withDocsTestService(newCmdRuntimeOutputContext(t, io.Discard, io.Discard), service)
	err := runKong(t, &DocsInsertDropdownCmd{}, []string{"doc1", "--definition", "Status", "--option", "💡 Proposed", "--at", "TODO"}, ctx, &RootFlags{Account: "a@b.com"})
	if err != nil {
		t.Fatal(err)
	}
	if reads != 1 || written.WriteControl == nil || written.WriteControl.RequiredRevisionId != "rev1" {
		t.Fatalf("mixed snapshot: reads=%d writeControl=%+v", reads, written.WriteControl)
	}
	if len(written.Requests) != 2 || written.Requests[1].InsertDropdown.SelectedOptionId != "dropdownItem.proposed" {
		t.Fatalf("requests=%+v", written.Requests)
	}
}

func TestForkDropdownIDShapedLabels(t *testing.T) {
	doc := docsDropdownTestDoc()
	def := doc.Tabs[0].DocumentTab.DropdownDefinitions["kix.status"]
	def.DropdownDefinitionProperties.Title = "kix.display"
	def.DropdownDefinitionProperties.Options[1].DisplayValue = "dropdownItem.display"
	doc.Tabs[0].DocumentTab.DropdownDefinitions["kix.status"] = def
	rec := &docsAtAnchorRecorder{}
	service := setupDocsAtAnchorTestService(t, doc, rec)
	ctx := withDocsTestService(newCmdRuntimeOutputContext(t, io.Discard, io.Discard), service)
	if err := runKong(t, &DocsInsertDropdownCmd{}, []string{"doc1", "--definition", "kix.display", "--option", "dropdownItem.display", "--index", "9"}, ctx, &RootFlags{Account: "a@b.com"}); err != nil {
		t.Fatal(err)
	}
	got := rec.batchRequests[0][0].InsertDropdown
	if got.DropdownDefinitionId != "kix.status" || got.SelectedOptionId != "dropdownItem.proposed" {
		t.Fatalf("ID-shaped labels treated as IDs: %+v", got)
	}
}

func TestForkDropdownAmbiguousTabDoesNotWrite(t *testing.T) {
	doc := docsDropdownTwoTabDoc()
	doc.RevisionId = "rev1"
	doc.Tabs[0].TabProperties.Title = "Plan"
	doc.Tabs[1].TabProperties.Title = "plan"
	rec := &docsAtAnchorRecorder{}
	service := setupDocsAtAnchorTestService(t, doc, rec)
	ctx := withDocsTestService(newCmdRuntimeOutputContext(t, io.Discard, io.Discard), service)
	err := runKong(t, &DocsInsertDropdownCmd{}, []string{"doc1", "--definition", "Status", "--tab", "plan", "--at", "Status"}, ctx, &RootFlags{Account: "a@b.com"})
	if err == nil || !strings.Contains(err.Error(), "ambiguous") || len(rec.batchRequests) != 0 {
		t.Fatalf("error=%v writes=%d", err, len(rec.batchRequests))
	}
}

func TestForkDropdownMissingRevisionDoesNotWrite(t *testing.T) {
	doc := docsDropdownTestDoc()
	doc.RevisionId = ""
	rec := &docsAtAnchorRecorder{}
	service := setupDocsAtAnchorTestService(t, doc, rec)
	ctx := withDocsTestService(newCmdRuntimeOutputContext(t, io.Discard, io.Discard), service)
	err := runKong(t, &DocsInsertDropdownCmd{}, []string{"doc1", "--definition", "Status", "--index", "9"}, ctx, &RootFlags{Account: "a@b.com"})
	if err == nil || !strings.Contains(err.Error(), "revision") || len(rec.batchRequests) != 0 {
		t.Fatalf("error=%v writes=%d", err, len(rec.batchRequests))
	}
}

func TestForkDropdownBatchRecoveryKeepsAnchor(t *testing.T) {
	for _, mode := range []string{"continue", "split", "oversized", "prior-saved"} {
		t.Run(mode, func(t *testing.T) {
			count := 1
			if mode == "oversized" {
				count = 499
			}
			store, state, ctx := prepareDocsBatchEndTest(t, count)
			raw, err := marshalDocsBatchRequests([]*docs.Request{{DeleteContentRange: &docs.DeleteContentRangeRequest{Range: &docs.Range{StartIndex: 1, EndIndex: 5}}}, {InsertDropdown: &docs.InsertDropdownRequest{DropdownDefinitionId: "kix.missing", Location: &docs.Location{Index: 1}}}})
			if err != nil {
				t.Fatal(err)
			}
			_, err = store.Append(docsbatch.AppendOptions{BatchID: state.BatchID, Command: "docs.insert-dropdown", DropdownSnapshotRevisionID: "rev1", Identity: docsbatch.Identity{Service: docsbatch.ServiceDocs, DocumentID: "doc1", Account: "user@example.com", Client: "default"}, RevisionID: "rev1", Requests: raw})
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"code":400,"message":"invalid dropdown"}}`)
			}))
			defer server.Close()
			ctx = withDocsBatchHTTPTest(t, ctx, server)
			command := &BatchEndCmd{BatchID: state.BatchID, ContinueOnError: mode == "continue", AutoSplit: mode == "split"}
			err = command.Run(ctx, &RootFlags{})
			if err == nil || (!strings.Contains(err.Error(), "atomic") && !strings.Contains(err.Error(), "first pair")) || calls != 0 {
				t.Fatalf("mode=%s error=%v provider calls=%d", mode, err, calls)
			}
			retained, err := store.Get(state.BatchID)
			if err != nil || len(retained.Requests) != count+2 {
				t.Fatalf("batch changed: %+v %v", retained, err)
			}
		})
	}
}

func TestForkDropdownAnchorRequiresEmptyBatch(t *testing.T) {
	store, state, ctx := prepareDocsBatchEndTest(t, 1)
	doc := docsDropdownTestDoc()
	doc.RevisionId = "rev1"
	rec := &docsAtAnchorRecorder{}
	service := setupDocsAtAnchorTestService(t, doc, rec)
	ctx = withDocsTestService(ctx, service)
	err := runKong(t, &DocsInsertDropdownCmd{}, []string{"doc1", "--definition", "Status", "--at", "TODO", "--batch", state.BatchID}, ctx, &RootFlags{Account: "user@example.com"})
	if err == nil || !strings.Contains(err.Error(), "empty batch") || len(rec.batchRequests) != 0 {
		t.Fatalf("error=%v writes=%d", err, len(rec.batchRequests))
	}
	retained, err := store.Get(state.BatchID)
	if err != nil || len(retained.Requests) != 1 {
		t.Fatalf("batch changed: %+v %v", retained, err)
	}
}

func TestForkDropdownLegacySavedBatchRequiresSnapshot(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		t.Run(fmt.Sprint(dryRun), func(t *testing.T) {
			store, state, ctx := prepareDocsBatchEndTest(t, 0)
			raw, err := marshalDocsBatchRequests([]*docs.Request{{DeleteContentRange: &docs.DeleteContentRangeRequest{Range: &docs.Range{StartIndex: 1, EndIndex: 5}}}, {InsertDropdown: &docs.InsertDropdownRequest{DropdownDefinitionId: "kix.old", Location: &docs.Location{Index: 1}}}})
			if err != nil {
				t.Fatal(err)
			}
			_, err = store.Append(docsbatch.AppendOptions{BatchID: state.BatchID, Command: "docs.insert-dropdown", Identity: docsbatch.Identity{Service: docsbatch.ServiceDocs, DocumentID: "doc1", Account: "user@example.com", Client: "default"}, RevisionID: "rev1", Requests: raw})
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { calls++; _, _ = io.WriteString(w, `{}`) }))
			defer server.Close()
			ctx = withDocsBatchHTTPTest(t, ctx, server)
			err = (&BatchEndCmd{BatchID: state.BatchID}).Run(ctx, &RootFlags{DryRun: dryRun})
			if err == nil || !strings.Contains(err.Error(), "snapshot evidence") || calls != 0 {
				t.Fatalf("error=%v calls=%d", err, calls)
			}
			retained, err := store.Get(state.BatchID)
			if err != nil || len(retained.Requests) != 2 {
				t.Fatalf("batch changed: %+v %v", retained, err)
			}
		})
	}
}

func TestForkDropdownUnanchoredBatchRequiresAtomicSubmission(t *testing.T) {
	for _, mode := range []string{"continue", "split", "oversized"} {
		t.Run(mode, func(t *testing.T) {
			count := 1
			if mode == "oversized" {
				count = 500
			}
			store, state, ctx := prepareDocsBatchEndTest(t, count)
			raw, err := marshalDocsBatchRequests([]*docs.Request{{InsertDropdown: &docs.InsertDropdownRequest{DropdownDefinitionId: "kix.status", Location: &docs.Location{Index: 1}}}})
			if err != nil {
				t.Fatal(err)
			}
			_, err = store.Append(docsbatch.AppendOptions{BatchID: state.BatchID, Command: "docs.insert-dropdown", DropdownSnapshotRevisionID: "rev1", Identity: docsbatch.Identity{Service: docsbatch.ServiceDocs, DocumentID: "doc1", Account: "user@example.com", Client: "default"}, RevisionID: "rev1", Requests: raw})
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { calls++; _, _ = io.WriteString(w, `{}`) }))
			defer server.Close()
			ctx = withDocsBatchHTTPTest(t, ctx, server)
			err = (&BatchEndCmd{BatchID: state.BatchID, ContinueOnError: mode == "continue", AutoSplit: mode == "split"}).Run(ctx, &RootFlags{})
			if err == nil || !strings.Contains(err.Error(), "atomic") || calls != 0 {
				t.Fatalf("mode=%s err=%v calls=%d", mode, err, calls)
			}
			retained, err := store.Get(state.BatchID)
			if err != nil || len(retained.Requests) != count+1 {
				t.Fatalf("batch changed %+v %v", retained, err)
			}
		})
	}
}
