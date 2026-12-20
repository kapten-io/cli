package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/kapten-io/cli/internal/contextstore"
	"github.com/kapten-io/cli/internal/credentialstore"
)

// pagedProjects answers GET /project with total projects, in pages of
// page[limit] projects (10 when not set, as the Engine), and links the next
// page as the Engine does.
func pagedProjects(t *testing.T, total int) (*httptest.Server, func() []string) {
	t.Helper()
	var mutex sync.Mutex
	var pages []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/project" {
			http.NotFound(w, r)
			return
		}
		query := r.URL.Query()
		page := query.Get("page[number]")
		mutex.Lock()
		pages = append(pages, page)
		mutex.Unlock()
		number, limit := 1, 10
		if page != "" {
			number, _ = strconv.Atoi(page)
		}
		if value := query.Get("page[limit]"); value != "" {
			limit, _ = strconv.Atoi(value)
		}
		totalPages := (total + limit - 1) / limit
		next := any(nil)
		if number < totalPages {
			next = number + 1
			query.Set("page[number]", strconv.Itoa(number+1))
			w.Header().Set("Link", fmt.Sprintf(`<?%s>; rel="next"`, query.Encode()))
		}
		records := []any{}
		for index := (number-1)*limit + 1; index <= min(number*limit, total); index++ {
			records = append(records, map[string]any{
				"id":   fmt.Sprintf("00000000-0000-4000-8000-%012d", index),
				"name": fmt.Sprintf("project-%02d", index),
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"records":    records,
			"pagination": map[string]any{"total_records": total, "current_page": number, "total_pages": totalPages, "next_page": next, "prev_page": nil},
		})
	}))
	t.Cleanup(server.Close)
	t.Setenv("KAPTEN_CONFIG_DIR", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("KAPTEN_API_URL", server.URL)
	if err := contextstore.Save(contextstore.Config{Version: 1, Active: "paged", Contexts: []contextstore.Context{{Name: "paged", APIURL: server.URL, CredentialKey: "paged"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := credentialstore.New("kapten", contextstore.CredentialsPath()).Set("paged", keyed(t, credentialstore.Token{AccessToken: "paged-token", TokenType: "Bearer"})); err != nil {
		t.Fatal(err)
	}
	return server, func() []string {
		mutex.Lock()
		defer mutex.Unlock()
		return append([]string(nil), pages...)
	}
}

func TestListShowsEveryPageIntegration(t *testing.T) {
	_, pages := pagedProjects(t, 2)
	var out, diagnostics bytes.Buffer
	if err := New(&out, &diagnostics).Run([]string{"kapten", "projects", "list", "--rsh-no-cache", "--page-limit", "1"}); err != nil {
		t.Fatalf("list failed: %v; %s", err, &diagnostics)
	}
	for _, name := range []string{"project-01", "project-02"} {
		if !strings.Contains(out.String(), name) {
			t.Fatalf("output misses %s: %s", name, &out)
		}
	}
	if got := strings.Join(pages(), ","); got != ",2" {
		t.Fatalf("pages requested = %q, want the first page, then 2", got)
	}
}

func TestListJSONHoldsEveryPageIntegration(t *testing.T) {
	pagedProjects(t, 2)
	var out, diagnostics bytes.Buffer
	if err := New(&out, &diagnostics).Run([]string{"kapten", "projects", "list", "--rsh-no-cache", "--page-limit", "1", "-o", "json"}); err != nil {
		t.Fatalf("list failed: %v; %s", err, &diagnostics)
	}
	if !strings.Contains(out.String(), "project-01") || !strings.Contains(out.String(), "project-02") {
		t.Fatalf("JSON misses a page: %s", &out)
	}
	var body struct {
		Records    []any          `json:"records"`
		Pagination map[string]any `json:"pagination"`
	}
	if err := json.Unmarshal(out.Bytes(), &body); err != nil {
		t.Fatalf("JSON output: %v; %s", err, &out)
	}
	if len(body.Records) != 2 || body.Pagination["next_page"] != nil {
		t.Fatalf("records = %d, next_page = %v; want 2 records and no page left", len(body.Records), body.Pagination["next_page"])
	}
}

func TestListShowsMoreThanTwentyFivePagesIntegration(t *testing.T) {
	_, pages := pagedProjects(t, 30)
	var out, diagnostics bytes.Buffer
	if err := New(&out, &diagnostics).Run([]string{"kapten", "projects", "list", "--rsh-no-cache", "--page-limit", "1", "-o", "json"}); err != nil {
		t.Fatalf("list failed: %v; %s", err, &diagnostics)
	}
	if !strings.Contains(out.String(), "project-30") || len(pages()) != 30 {
		t.Fatalf("pages requested = %d, want 30; %s", len(pages()), &diagnostics)
	}
}

func TestListKeepsAPageCapAskedForIntegration(t *testing.T) {
	for _, test := range []struct {
		total    int
		requests int
		next     any
	}{
		{total: 5, requests: 3, next: float64(4)},
		{total: 2, requests: 2, next: nil},
	} {
		_, pages := pagedProjects(t, test.total)
		var out, diagnostics bytes.Buffer
		if err := New(&out, &diagnostics).Run([]string{"kapten", "projects", "list", "--rsh-no-cache", "--page-limit", "1", "--rsh-max-pages", "3", "-o", "json"}); err != nil {
			t.Fatalf("list failed: %v; %s", err, &diagnostics)
		}
		if got := len(pages()); got != test.requests {
			t.Fatalf("%d pages: pages requested = %d, want %d", test.total, got, test.requests)
		}
		var body struct {
			Pagination map[string]any `json:"pagination"`
		}
		if err := json.Unmarshal(out.Bytes(), &body); err != nil {
			t.Fatalf("JSON output: %v; %s", err, &out)
		}
		if body.Pagination["next_page"] != test.next {
			t.Fatalf("%d pages: next_page = %v, want %v", test.total, body.Pagination["next_page"], test.next)
		}
	}
}

func TestListOfOnePageIntegration(t *testing.T) {
	_, pages := pagedProjects(t, 3)
	var out, diagnostics bytes.Buffer
	if err := New(&out, &diagnostics).Run([]string{"kapten", "-o", "json", "projects", "list", "--rsh-no-cache", "--page-limit", "1", "--page-number", "2"}); err != nil {
		t.Fatalf("list failed: %v; %s", err, &diagnostics)
	}
	if strings.Contains(out.String(), "project-01") || !strings.Contains(out.String(), "project-02") {
		t.Fatalf("output = %s, want page 2 only", &out)
	}
	if got := strings.Join(pages(), ","); got != "2" {
		t.Fatalf("pages requested = %s, want 2", got)
	}
}

func TestListCappedByPagesNamesTheNextPageOfTheAskedSizeIntegration(t *testing.T) {
	pagedProjects(t, 5)
	var out, diagnostics bytes.Buffer
	if err := New(&out, &diagnostics).Run([]string{"kapten", "projects", "list", "--rsh-no-cache", "--page-limit", "2", "--rsh-max-pages", "2", "-o", "json"}); err != nil {
		t.Fatalf("list failed: %v; %s", err, &diagnostics)
	}
	var body struct {
		Records    []any          `json:"records"`
		Pagination map[string]any `json:"pagination"`
	}
	if err := json.Unmarshal(out.Bytes(), &body); err != nil {
		t.Fatalf("JSON output: %v; %s", err, &out)
	}
	if len(body.Records) != 4 || body.Pagination["next_page"] != float64(3) {
		t.Fatalf("records = %d, next_page = %v; want 4 records and page 3 next", len(body.Records), body.Pagination["next_page"])
	}
}

func TestListCappedNamesTheNextPageOfTheEffectivePageSizeIntegration(t *testing.T) {
	for _, limit := range [][]string{{"--page-limit", "10", "--page-limit", "20"}, {"-q", "page[limit]=20"}} {
		pagedProjects(t, 100)
		var out, diagnostics bytes.Buffer
		args := append([]string{"kapten", "projects", "list", "--rsh-no-cache"}, limit...)
		if err := New(&out, &diagnostics).Run(append(args, "--rsh-max-pages", "2", "-o", "json")); err != nil {
			t.Fatalf("%q: list failed: %v; %s", limit, err, &diagnostics)
		}
		var body struct {
			Records    []any          `json:"records"`
			Pagination map[string]any `json:"pagination"`
		}
		if err := json.Unmarshal(out.Bytes(), &body); err != nil {
			t.Fatalf("%q: JSON output: %v; %s", limit, err, &out)
		}
		if len(body.Records) != 40 || body.Pagination["next_page"] != float64(3) {
			t.Fatalf("%q: records = %d, next_page = %v; want 40 records and page 3 next", limit, len(body.Records), body.Pagination["next_page"])
		}
	}
}
