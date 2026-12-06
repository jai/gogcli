package cmd

import (
	"context"
	"strings"
	"testing"

	nethtml "golang.org/x/net/html"
	"google.golang.org/api/gmail/v1"
)

func TestForkQuoteFallbackTextCannotBecomeMarkup(t *testing.T) {
	source := `<html><body><noscript>&lt;style&gt;body{color:red}&lt;/style&gt;<p>Fallback</p></noscript><p>Original</p></body></html>`
	output := quoteHTMLContent(source)
	for range 2 {
		doc, err := nethtml.ParseWithOptions(strings.NewReader(output), nethtml.ParseOptionEnableScripting(false))
		if err != nil {
			t.Fatal(err)
		}
		var walk func(*nethtml.Node)
		walk = func(n *nethtml.Node) {
			if n.Type == nethtml.ElementNode && (n.Data == "style" || n.Data == "link") {
				t.Fatal("escaped fallback text became an active stylesheet")
			}
			for child := n.FirstChild; child != nil; child = child.NextSibling {
				walk(child)
			}
		}
		walk(doc)
		output = quoteHTMLContent(output)
	}
	if !strings.Contains(output, "&lt;style&gt;") || !strings.Contains(output, "Fallback") {
		t.Fatal("lost escaped fallback text")
	}
}

func TestForkForwardPreservesExplicitFilesNotUnusedInlineParts(t *testing.T) {
	payload := &gmail.MessagePart{Parts: []*gmail.MessagePart{
		{MimeType: "image/png", Filename: "unused.png", Headers: []*gmail.MessagePartHeader{{Name: "Content-ID", Value: "<unused>"}, {Name: "Content-Disposition", Value: "inline"}}, Body: &gmail.MessagePartBody{Data: "aW1hZ2U"}},
		{MimeType: "text/plain", Filename: "keep.txt", Headers: []*gmail.MessagePartHeader{{Name: "Content-Disposition", Value: "attachment"}}, Body: &gmail.MessagePartBody{Data: "ZmlsZQ"}},
	}}
	parts, err := preserveForwardMessageParts(context.Background(), nil, "fixture", payload, `<style>body{background:url(cid:unused)}</style><p>Original</p>`, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 1 || parts[0].Filename != "keep.txt" {
		t.Fatalf("unused inline part was reclassified as a file: %+v", parts)
	}
}

func TestForkMissingInlineDraftSupportsFallbackImage(t *testing.T) {
	fixture := newInlineDraftFixture(`<html><body><noscript><img src="cid:missing@example.com" alt="Fallback"></noscript><p>Original</p></body></html>`)
	result, draft, calls := executeInlineDraftFixture(t, fixture, "gmail", "drafts", "reply", "msg-1", "--body", "Thanks", "--missing-inline-images", "placeholder")
	if result.err != nil || draft == nil || calls.posts != 1 || calls.raw != 1 || !strings.Contains(result.stdout, `"degraded": true`) {
		t.Fatalf("fallback image not replaced: error=%v calls=%+v output=%q", result.err, calls, result.stdout)
	}
}

func TestForkForwardKeepsStandaloneInlineFile(t *testing.T) {
	payload := &gmail.MessagePart{Parts: []*gmail.MessagePart{{MimeType: "image/png", Filename: "standalone.png", Headers: []*gmail.MessagePartHeader{{Name: "Content-Disposition", Value: "inline"}}, Body: &gmail.MessagePartBody{Data: "aW1hZ2U"}}}}
	parts, err := preserveForwardMessageParts(context.Background(), nil, "fixture", payload, "<p>Original</p>", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 1 || parts[0].Filename != "standalone.png" {
		t.Fatalf("standalone file was lost: %+v", parts)
	}
}

func TestForkForwardDropsRemovedCidWithoutDisposition(t *testing.T) {
	payload := &gmail.MessagePart{Parts: []*gmail.MessagePart{{MimeType: "image/png", Filename: "unused.png", Headers: []*gmail.MessagePartHeader{{Name: "Content-ID", Value: "<unused>"}}, Body: &gmail.MessagePartBody{Data: "aW1hZ2U"}}}}
	parts, err := preserveForwardMessageParts(context.Background(), nil, "fixture", payload, `<style>body{background:url(cid:unused)}</style><p>Original</p>`, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 0 {
		t.Fatalf("removed CID reclassified as a file: %+v", parts)
	}
}

func TestForkForwardKeepsFileInsideRemovedCidContainer(t *testing.T) {
	payload := &gmail.MessagePart{Parts: []*gmail.MessagePart{{MimeType: "multipart/mixed", Headers: []*gmail.MessagePartHeader{{Name: "Content-ID", Value: "<container>"}}, Parts: []*gmail.MessagePart{{MimeType: "application/pdf", Filename: "keep.pdf", Headers: []*gmail.MessagePartHeader{{Name: "Content-Disposition", Value: "attachment"}}, Body: &gmail.MessagePartBody{Data: "ZmlsZQ"}}}}}}
	parts, err := preserveForwardMessageParts(context.Background(), nil, "fixture", payload, `<link rel="stylesheet" href="cid:container"><p>Original</p>`, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 1 || parts[0].Filename != "keep.pdf" {
		t.Fatalf("explicit child attachment was lost: %+v", parts)
	}
}
