package cmd

import (
	"context"
	"io"
	"strings"
	"testing"

	"google.golang.org/api/docs/v1"
	"google.golang.org/api/gmail/v1"
)

func TestForkQuoteNoscriptCannotRetainGlobalStyles(t *testing.T) {
	for _, source := range []string{
		`<html><body><noscript><style>*{color:red}</style><link rel="stylesheet" href="https://example.test/x.css"><p>Fallback</p></noscript><p>Original</p></body></html>`,
		`<noscript><style>*{color:red}</style><p>Fallback</p></noscript><p>Original</p>`,
	} {
		got := quoteHTMLContent(source)
		if strings.Contains(got, "<style") || strings.Contains(got, "<link") || !strings.Contains(got, "Fallback") || !strings.Contains(got, "Original") {
			t.Fatalf("global stylesheet or text loss: %s", got)
		}
	}
}

func TestForkQuoteCollectsOnlyRetainedInlineResources(t *testing.T) {
	for _, policy := range []string{missingInlineImagesError, missingInlineImagesPlaceholder} {
		msg := &gmail.Message{Id: "fixture", Payload: &gmail.MessagePart{MimeType: "text/html", Body: &gmail.MessagePartBody{Data: "T3JpZ2luYWw"}}}
		info := &replyInfo{BodyHTML: `<style>body{background:url(cid:removed)}</style><p>Original</p>`}
		if err := prepareReplyInlineResources(context.Background(), nil, msg, info, policy); err != nil {
			t.Fatalf("discarded style must not require its missing CID: %v", err)
		}
		if len(info.InlineResources) != 0 || len(info.InlineImageWarnings) != 0 || strings.Contains(info.BodyHTML, "cid:removed") {
			t.Fatalf("retained discarded style resource: %+v", info)
		}
	}
}

func TestForkDocsBulletClearDoesNotWidenOtherFormatting(t *testing.T) {
	for _, end := range []int64{2, 20} {
		var batches [][]*docs.Request
		svc := newDocsBatchUpdateRecordingTestService(t, docsBodyWithEndIndex(end), &batches, nil, nil)
		ctx := withDocsTestService(newCmdRuntimeOutputContext(t, io.Discard, io.Discard), svc)
		if err := runKong(t, &DocsFormatCmd{}, []string{"doc1", "--no-bullets", "--named-style", "HEADING_1", "--bold"}, ctx, &RootFlags{Account: "fixture@example.test"}); err != nil {
			t.Fatal(err)
		}
		sawClear := false
		for _, batch := range batches {
			for _, r := range batch {
				if r.DeleteParagraphBullets != nil {
					sawClear = true
					if r.DeleteParagraphBullets.Range.EndIndex != end {
						t.Fatal("bullet clear missed terminal paragraph")
					}
				}
				if r.UpdateParagraphStyle != nil && r.UpdateParagraphStyle.Range.EndIndex != end-1 {
					t.Fatalf("paragraph style widened to terminal newline: %+v", r.UpdateParagraphStyle.Range)
				}
				if r.UpdateTextStyle != nil && r.UpdateTextStyle.Range.EndIndex != end-1 {
					t.Fatalf("text style widened to terminal newline: %+v", r.UpdateTextStyle.Range)
				}
			}
		}
		if !sawClear {
			t.Fatal("missing bullet removal")
		}
	}
}

func TestForkQuoteRetainsNoscriptInlineReferences(t *testing.T) {
	got := referencedContentIDs(quoteHTMLContent(`<noscript><img src="cid:kept"></noscript>`))
	if len(got) != 1 || got[0] != "kept" {
		t.Fatalf("lost fallback image reference: %v", got)
	}
}
