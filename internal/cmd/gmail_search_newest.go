package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/mail"
	"os"
	"path/filepath"
	"strings"

	"google.golang.org/api/gmail/v1"

	"github.com/openclaw/gogcli/internal/authclient"
	"github.com/openclaw/gogcli/internal/googleapi"
	"github.com/openclaw/gogcli/internal/ui"
)

const (
	newestCursorPrefix    = "gog-newest-v1:"
	newestMaxThreads      = 10000
	newestMaxCursorBytes  = 512 * 1024
	newestMaxCallsPerPage = 100
	newestMaxAllCalls     = 10_000 * newestMaxCallsPerPage
)

type newestSearchCursor struct {
	Query string   `json:"q"`
	Page  string   `json:"p"`
	Seen  []string `json:"s"`
}

func readNewestPageFile(path string) (string, error) {
	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		return "", fmt.Errorf("read newest page file: %w", err)
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, newestMaxCursorBytes+1))
	if err != nil {
		return "", fmt.Errorf("read newest page file: %w", err)
	}
	if len(raw) > newestMaxCursorBytes {
		return "", usage("--page-file exceeds 512 KiB; narrow the query")
	}
	page := strings.TrimSpace(string(raw))
	if page == "" {
		return "", usage("--page-file is empty")
	}
	return page, nil
}

func printGmailSearchPageHint(u *ui.UI, token string, newest bool) {
	if newest && len(token) > 32*1024 {
		u.Err().Linef("# More results: save this cursor to a file and use --newest --page-file <path>, or use --all/--all-pages:\n%s", token)
		return
	}
	printNextPageHintWithAll(u, token, "--all/--all-pages")
}

// newestCursorAccount uses the Gmail profile when the configured account is
// only a label. The separate binding rejects old cursors based on such labels.
func newestCursorAccount(ctx context.Context, svc *gmail.Service, flags *RootFlags, account string) (string, error) {
	if !hasDirectAccessToken(flags) && authclient.AccessTokenFromContext(ctx) == "" && !isADCAuthMode(flags) && !googleapi.APIBaseURLEnabled(ctx) {
		return account, nil
	}
	profile, err := svc.Users.GetProfile("me").Fields("emailAddress").Context(ctx).Do()
	if err != nil {
		return "", fmt.Errorf("verify Gmail mailbox identity for --newest cursor: %w", err)
	}
	email := strings.TrimSpace(profile.EmailAddress)
	if addr, parseErr := mail.ParseAddress(email); parseErr != nil || addr.Address != email {
		return "", usage("Gmail profile did not provide a mailbox identity for --newest cursor")
	}
	return "\x00profile\x00" + strings.ToLower(email), nil
}

// newestPageCycle uses Brent's cycle detection on provider tokens. It remembers
// one checkpoint and doubles the interval between checkpoints to detect loops
// of any length without retaining a token for every fetched page.
type newestPageCycle struct {
	checkpoint string
	interval   int
	steps      int
}

func (g *newestPageCycle) repeats(current, next string) bool {
	if g.interval == 0 {
		g.checkpoint, g.interval = current, 1
	}
	if next == g.checkpoint {
		return true
	}
	g.steps++
	if g.steps == g.interval {
		g.checkpoint, g.interval, g.steps = next, g.interval*2, 0
	}
	return false
}

// Consume whole message pages sized to remaining capacity so a continuation
// never drops the tail of a provider page. All-pages scans keep the deduplication
// state in memory, and only a paged search encodes a continuation.
func newestMatchingThreads(ctx context.Context, svc *gmail.Service, account, query, page string, limit int64, all bool) ([]*gmail.Thread, map[string]string, string, error) {
	fingerprint := sha256.Sum256([]byte(account + "\x00" + query))
	binding := hex.EncodeToString(fingerprint[:])
	cursor := newestSearchCursor{Query: binding}
	if page != "" {
		if !strings.HasPrefix(page, newestCursorPrefix) || len(page) > newestMaxCursorBytes {
			return nil, nil, "", usage("invalid --newest cursor; restart the search")
		}
		raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(page, newestCursorPrefix))
		if err != nil {
			return nil, nil, "", usage("invalid --newest cursor")
		}
		if err = json.Unmarshal(raw, &cursor); err != nil || cursor.Query != binding || cursor.Page == "" || len(cursor.Seen) > newestMaxThreads {
			return nil, nil, "", usage("--newest cursor does not match this account and query; restart the search")
		}
	}
	seen := make(map[string]bool, len(cursor.Seen))
	for _, id := range cursor.Seen {
		seen[id] = true
	}
	threads := make([]*gmail.Thread, 0)
	selected := make(map[string]string)
	maxCalls := newestMaxCallsPerPage
	if all {
		maxCalls = newestMaxAllCalls
	}
	var cycle newestPageCycle
	for calls := 0; calls < maxCalls; calls++ {
		pageSize := limit
		if !all {
			pageSize -= int64(len(threads))
		}
		opts := newGmailSearchRequestOptions(query, min(pageSize, 500), cursor.Page)
		resp, err := applyGmailMessageListOptions(svc.Users.Messages.List("me"), opts).Fields("messages(id,threadId),nextPageToken").Context(ctx).Do()
		if err != nil {
			return nil, nil, "", err
		}
		for _, msg := range resp.Messages {
			if msg == nil || msg.Id == "" || msg.ThreadId == "" || seen[msg.ThreadId] {
				continue
			}
			if len(seen) >= newestMaxThreads {
				return nil, nil, "", usage("--newest supports up to 10000 distinct threads; narrow the query")
			}
			seen[msg.ThreadId] = true
			if !all {
				cursor.Seen = append(cursor.Seen, msg.ThreadId)
			}
			threads = append(threads, &gmail.Thread{Id: msg.ThreadId})
			selected[msg.ThreadId] = msg.Id
		}
		if resp.NextPageToken == "" {
			return threads, selected, "", nil
		}
		if resp.NextPageToken == cursor.Page || (all && cycle.repeats(cursor.Page, resp.NextPageToken)) {
			return nil, nil, "", fmt.Errorf("gmail repeated a message page token")
		}
		cursor.Page = resp.NextPageToken
		if !all && int64(len(threads)) >= limit {
			break
		}
	}
	if all {
		return nil, nil, "", fmt.Errorf("pagination exceeded max pages")
	}
	raw, err := json.Marshal(cursor)
	if err != nil {
		return nil, nil, "", err
	}
	token := newestCursorPrefix + base64.RawURLEncoding.EncodeToString(raw)
	if len(token) > newestMaxCursorBytes {
		return nil, nil, "", usage("--newest cursor exceeds size limit; narrow the query")
	}
	return threads, selected, token, nil
}
