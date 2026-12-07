package cmd

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/alecthomas/kong"
	"google.golang.org/api/docs/v1"

	"github.com/openclaw/gogcli/internal/docsedit"
	"github.com/openclaw/gogcli/internal/outfmt"
	"github.com/openclaw/gogcli/internal/ui"
)

type DocsInsertDropdownCmd struct {
	DocID      string `arg:"" name:"docId" help:"Doc ID"`
	Definition string `name:"definition" required:"" help:"Dropdown definition ID or title (see docs list-dropdowns)"`
	Option     string `name:"option" help:"Option ID or display value to select (default: the definition's first option)"`
	Index      *int64 `name:"index" help:"Character index to insert at. Omit or use --at-end for end-of-doc."`
	At         string `name:"at" help:"Anchor by literal text, delete the match, and insert the dropdown there"`
	Occurrence *int   `name:"occurrence" help:"Use the Nth --at match (1-based; required when --at is ambiguous)"`
	MatchCase  bool   `name:"match-case" help:"Use case-sensitive --at matching"`
	AtEnd      bool   `name:"at-end" help:"Insert at end-of-doc/tab (mutually exclusive with --index)"`
	Tab        string `name:"tab" help:"Target a specific tab by title or ID (see docs list-tabs)"`
	Batch      string `name:"batch" help:"Append requests to a persisted Docs batch (anchored replacements require an empty batch; dropdown batches require atomic submission)"`
}

type DocsListDropdownsCmd struct {
	DocID string `arg:"" name:"docId" help:"Doc ID"`
	Tab   string `name:"tab" help:"Only list dropdowns defined in this tab (title or ID)"`
}

type docsDropdownDefinitionInfo struct {
	TabID   string                   `json:"tabId,omitempty"`
	ID      string                   `json:"id"`
	Title   string                   `json:"title,omitempty"`
	Options []docsDropdownOptionInfo `json:"options"`
}

type docsDropdownOptionInfo struct {
	ID    string `json:"id"`
	Value string `json:"value"`
}

func (c *DocsInsertDropdownCmd) Run(ctx context.Context, kctx *kong.Context, flags *RootFlags) error {
	definition := strings.TrimSpace(c.Definition)
	if definition == "" {
		return usage("empty --definition")
	}
	option := strings.TrimSpace(c.Option)
	loc := docsInsertLocationFlags{
		docID:      c.DocID,
		index:      c.Index,
		at:         c.At,
		atProvided: flagProvided(kctx, "at"),
		occurrence: c.Occurrence,
		matchCase:  c.MatchCase,
		replaceAt:  true,
		atEnd:      c.AtEnd,
		tab:        c.Tab,
		batch:      c.Batch,
	}
	payload := map[string]any{"definition": definition}
	if option != "" {
		payload["option"] = option
	}

	if err := dryRunDocsSingleInsert(ctx, flags, "docs.insert-dropdown", loc, payload); err != nil {
		return err
	}
	if err := validateDocsBatchTarget(ctx, flags, loc.batch, strings.TrimSpace(c.DocID)); err != nil {
		return err
	}
	svc, err := requireDocsService(ctx, flags)
	if err != nil {
		return err
	}
	document, err := fetchDocsDropdownDocument(ctx, svc, strings.TrimSpace(c.DocID))
	if err != nil {
		return err
	}
	tab, err := findDocsDropdownTab(flattenTabs(document.Tabs), c.Tab)
	if err != nil {
		return err
	}
	def, err := resolveDocsDropdownDefinition(docsDropdownDefinitionsFromTabs([]*docs.Tab{tab}), definition)
	if err != nil {
		return err
	}
	if len(def.Options) == 0 {
		return usage("dropdown definition has no options")
	}
	definition = def.ID
	if option != "" {
		selected, err := resolveDocsDropdownOption(def, option)
		if err != nil {
			return err
		}
		option = selected.ID
	}
	payload["definitionId"] = definition
	if option != "" {
		payload["optionId"] = option
	}
	loc.dropdownSnapshot = document

	req := &docs.Request{InsertDropdown: &docs.InsertDropdownRequest{
		DropdownDefinitionId: definition,
		SelectedOptionId:     option,
	}}
	return runDocsSingleInsert(ctx, flags, "docs.insert-dropdown", loc, req, payload)
}

func (c *DocsListDropdownsCmd) Run(ctx context.Context, flags *RootFlags) error {
	u := ui.FromContext(ctx)
	docID := strings.TrimSpace(c.DocID)
	if docID == "" {
		return usage("empty docId")
	}
	svc, err := requireDocsService(ctx, flags)
	if err != nil {
		return err
	}
	defs, err := fetchDocsDropdownDefinitions(ctx, svc, docID, c.Tab)
	if err != nil {
		return err
	}
	if outfmt.IsJSON(ctx) {
		return outfmt.WriteJSON(ctx, stdoutWriter(ctx), map[string]any{"documentId": docID, "dropdowns": defs})
	}
	u.Out().Linef("TAB\tDEFINITION\tTITLE\tOPTION\tVALUE")
	for _, def := range defs {
		if len(def.Options) == 0 {
			u.Out().Linef("%s\t%s\t%s\t\t", def.TabID, def.ID, def.Title)
			continue
		}
		for _, opt := range def.Options {
			u.Out().Linef("%s\t%s\t%s\t%s\t%s", def.TabID, def.ID, def.Title, opt.ID, opt.Value)
		}
	}
	return nil
}

// All dropdown metadata and placement come from one revision. Prefixes never
// distinguish an opaque ID from a user-visible title or option value.
func fetchDocsDropdownDocument(ctx context.Context, svc *docs.Service, docID string) (*docs.Document, error) {
	doc, err := svc.Documents.Get(docID).IncludeTabsContent(true).Context(ctx).Do()
	if err != nil {
		if isDocsNotFound(err) {
			return nil, docsNotFoundError(docID, err)
		}
		return nil, err
	}
	if doc == nil {
		return nil, errors.New("doc not found")
	}
	return doc, nil
}

func fetchDocsDropdownDefinitions(ctx context.Context, svc *docs.Service, docID, tabQuery string) ([]docsDropdownDefinitionInfo, error) {
	doc, err := fetchDocsDropdownDocument(ctx, svc, docID)
	if err != nil {
		return nil, err
	}
	tabs := flattenTabs(doc.Tabs)
	if strings.TrimSpace(tabQuery) != "" {
		tab, err := findDocsDropdownTab(tabs, tabQuery)
		if err != nil {
			return nil, err
		}
		tabs = []*docs.Tab{tab}
	}
	return docsDropdownDefinitionsFromTabs(tabs), nil
}

func findDocsDropdownTab(tabs []*docs.Tab, query string) (*docs.Tab, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		if len(tabs) == 0 {
			return nil, usage("document has no dropdown tabs")
		}
		return tabs[0], nil
	}
	for _, tab := range tabs {
		if tab.TabProperties != nil && tab.TabProperties.TabId == query {
			return tab, nil
		}
	}
	var matches []*docs.Tab
	for _, tab := range tabs {
		if tab.TabProperties != nil && strings.EqualFold(tab.TabProperties.Title, query) {
			matches = append(matches, tab)
		}
	}
	if len(matches) > 1 {
		return nil, usage("ambiguous tab title; pass the tab ID")
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	return nil, usagef("tab not found: %q", query)
}

func resolveDocsDropdownPlacement(doc *docs.Document, query string, placement docsedit.Placement) (docsResolvedPlacement, error) {
	if strings.TrimSpace(doc.RevisionId) == "" {
		return docsResolvedPlacement{}, errors.New("docs response omitted document revision")
	}
	tab, err := findDocsDropdownTab(flattenTabs(doc.Tabs), query)
	if err != nil {
		return docsResolvedPlacement{}, err
	}
	if tab.TabProperties == nil || strings.TrimSpace(tab.TabProperties.TabId) == "" || tab.DocumentTab == nil || tab.DocumentTab.Body == nil {
		return docsResolvedPlacement{}, usage("dropdown tab has no ID or body")
	}
	id := tab.TabProperties.TabId
	target := &docs.Document{DocumentId: doc.DocumentId, RevisionId: doc.RevisionId, Body: tab.DocumentTab.Body}
	facts := docsedit.PlacementFacts{TabID: id, RequiredRevisionID: doc.RevisionId}
	switch placement.Kind {
	case docsedit.PlacementEnd:
		facts.EndIndex = docsDocumentEndIndex(target)
	case docsedit.PlacementAnchor:
		matches := docsedit.FindTextRanges(target, placement.Anchor.Text, docsedit.SearchOptions{MatchCase: placement.Anchor.MatchCase, PreserveHTMLEntities: true, RequireTextSegment: true, TabID: id})
		match, matchErr := selectDocsAtAnchorMatch(placement.Anchor.Text, matches, placement.Anchor.Occurrence)
		if matchErr != nil {
			return docsResolvedPlacement{}, matchErr
		}
		facts.Anchor = &match
	case docsedit.PlacementIndex:
	default:
		return docsResolvedPlacement{}, usage("unsupported dropdown placement")
	}
	resolved, err := docsedit.ResolvePlacement(placement, facts)
	if err != nil {
		return docsResolvedPlacement{}, err
	}
	resolved.RequiredRevisionID = doc.RevisionId
	return docsResolvedPlacement{ResolvedPlacement: resolved, Document: doc}, nil
}

func docsDropdownDefinitionsFromTabs(tabs []*docs.Tab) []docsDropdownDefinitionInfo {
	out := make([]docsDropdownDefinitionInfo, 0)
	for _, tab := range tabs {
		if tab == nil || tab.DocumentTab == nil {
			continue
		}
		tabID := ""
		if tab.TabProperties != nil {
			tabID = tab.TabProperties.TabId
		}
		ids := make([]string, 0, len(tab.DocumentTab.DropdownDefinitions))
		for id := range tab.DocumentTab.DropdownDefinitions {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			def := tab.DocumentTab.DropdownDefinitions[id]
			info := docsDropdownDefinitionInfo{TabID: tabID, ID: id, Options: []docsDropdownOptionInfo{}}
			if def.DropdownDefinitionId != "" {
				info.ID = def.DropdownDefinitionId
			}
			if props := def.DropdownDefinitionProperties; props != nil {
				info.Title = props.Title
				for _, opt := range props.Options {
					if opt == nil {
						continue
					}
					info.Options = append(info.Options, docsDropdownOptionInfo{ID: opt.OptionId, Value: opt.DisplayValue})
				}
			}
			out = append(out, info)
		}
	}
	return out
}

func resolveDocsDropdownDefinition(defs []docsDropdownDefinitionInfo, query string) (docsDropdownDefinitionInfo, error) {
	for _, def := range defs {
		if def.ID == query {
			return def, nil
		}
	}
	var matches []docsDropdownDefinitionInfo
	for _, def := range defs {
		if def.Title != "" && strings.EqualFold(def.Title, query) {
			matches = append(matches, def)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return docsDropdownDefinitionInfo{}, usage(fmt.Sprintf("dropdown definition not found: %q (see docs list-dropdowns)", query))
	default:
		return docsDropdownDefinitionInfo{}, usage(fmt.Sprintf("dropdown title %q matches %d definitions; pass the definition ID", query, len(matches)))
	}
}

func resolveDocsDropdownOption(def docsDropdownDefinitionInfo, query string) (docsDropdownOptionInfo, error) {
	for _, opt := range def.Options {
		if opt.ID == query {
			return opt, nil
		}
	}
	var matches []docsDropdownOptionInfo
	for _, opt := range def.Options {
		if strings.EqualFold(opt.Value, query) {
			matches = append(matches, opt)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return docsDropdownOptionInfo{}, usagef("option %q matches several options; pass the option ID", query)
	}
	values := make([]string, 0, len(def.Options))
	for _, opt := range def.Options {
		values = append(values, fmt.Sprintf("%q", opt.Value))
	}
	return docsDropdownOptionInfo{}, usage(fmt.Sprintf("option %q not in dropdown %s (available: %s)", query, def.ID, strings.Join(values, ", ")))
}
