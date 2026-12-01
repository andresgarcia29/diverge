package notifier

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testMarker = "<!-- diverge:environment=previews/mr-1 -->"

type testNote struct {
	ID     int64  `json:"id"`
	Body   string `json:"body"`
	Author struct {
		ID       int64  `json:"id"`
		Username string `json:"username"`
	} `json:"author"`
}

func note(id int64, authorID int64, username, body string) testNote {
	n := testNote{ID: id, Body: body}
	n.Author.ID = authorID
	n.Author.Username = username
	return n
}

// notesServer answers /api/v4/user as the bot (id 7) and serves the given
// pages of notes, linking each page to the next.
func notesServer(t *testing.T, userStatus int, pages ...[]testNote) (*httptest.Server, *int) {
	t.Helper()
	userCalls := 0
	var ts *httptest.Server
	ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v4/user":
			userCalls++
			if userStatus != http.StatusOK {
				w.WriteHeader(userStatus)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 7, "username": "diverge-bot"})
		case "/api/v4/projects/group%2Fapp/merge_requests/1/notes", "/api/v4/projects/group/app/merge_requests/1/notes":
			page := 0
			_, _ = fmt.Sscanf(r.URL.Query().Get("page"), "%d", &page)
			if page < len(pages)-1 {
				w.Header().Set("Link", fmt.Sprintf(`<%s%s?page=%d>; rel="next"`, ts.URL, r.URL.EscapedPath(), page+1))
			}
			if page < len(pages) {
				_ = json.NewEncoder(w).Encode(pages[page])
				return
			}
			_ = json.NewEncoder(w).Encode([]testNote{})
		default:
			t.Errorf("unexpected request %s", r.URL.String())
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(ts.Close)
	return ts, &userCalls
}

func TestFindGitLabNoteID_ReturnsTheBotsNoteWithTheMarker(t *testing.T) {
	ts, _ := notesServer(t, http.StatusOK, []testNote{
		note(1, 99, "someone", "quoting "+testMarker),
		note(2, 7, "diverge-bot", "another preview"),
		note(3, 7, "diverge-bot", "Ready "+testMarker),
	})
	c := gitlabNotesClient{baseURL: ts.URL, token: "t", httpClient: ts.Client()}

	id, err := findGitLabNoteID(context.Background(), c, "", &cachedNotifierAuthor{}, "group%2Fapp", 1, testMarker)
	require.NoError(t, err)
	assert.Equal(t, int64(3), id, "a marker in someone else's note must not be adopted")
}

func TestFindGitLabNoteID_FollowsPagination(t *testing.T) {
	ts, _ := notesServer(t, http.StatusOK,
		[]testNote{note(1, 99, "someone", "unrelated")},
		[]testNote{note(2, 7, "diverge-bot", testMarker)},
	)
	c := gitlabNotesClient{baseURL: ts.URL, token: "t", httpClient: ts.Client()}

	id, err := findGitLabNoteID(context.Background(), c, "", &cachedNotifierAuthor{}, "group%2Fapp", 1, testMarker)
	require.NoError(t, err)
	assert.Equal(t, int64(2), id)
}

func TestFindGitLabNoteID_NoMatchIsZero(t *testing.T) {
	ts, _ := notesServer(t, http.StatusOK, []testNote{note(1, 7, "diverge-bot", "no marker here")})
	c := gitlabNotesClient{baseURL: ts.URL, token: "t", httpClient: ts.Client()}

	id, err := findGitLabNoteID(context.Background(), c, "", &cachedNotifierAuthor{}, "group%2Fapp", 1, testMarker)
	require.NoError(t, err)
	assert.Zero(t, id)
}

func TestFindGitLabNoteID_EmptyMarkerSkipsTheLookup(t *testing.T) {
	ts, userCalls := notesServer(t, http.StatusOK)
	c := gitlabNotesClient{baseURL: ts.URL, token: "t", httpClient: ts.Client()}

	id, err := findGitLabNoteID(context.Background(), c, "", &cachedNotifierAuthor{}, "group%2Fapp", 1, "")
	require.NoError(t, err)
	assert.Zero(t, id)
	assert.Zero(t, *userCalls)
}

func TestResolveGitLabAuthor_CachesTheIdentity(t *testing.T) {
	ts, userCalls := notesServer(t, http.StatusOK)
	c := gitlabNotesClient{baseURL: ts.URL, token: "t", httpClient: ts.Client()}
	cache := &cachedNotifierAuthor{}

	for i := 0; i < 2; i++ {
		id, username, err := resolveGitLabAuthor(context.Background(), c, "", cache)
		require.NoError(t, err)
		assert.Equal(t, int64(7), id)
		assert.Equal(t, "diverge-bot", username)
	}
	assert.Equal(t, 1, *userCalls)
}

func TestResolveGitLabAuthor_UnauthorizedTokenIsNotAnError(t *testing.T) {
	ts, _ := notesServer(t, http.StatusUnauthorized)
	c := gitlabNotesClient{baseURL: ts.URL, token: "t", httpClient: ts.Client()}

	id, username, err := resolveGitLabAuthor(context.Background(), c, "", &cachedNotifierAuthor{})
	require.NoError(t, err)
	assert.Zero(t, id)
	assert.Empty(t, username)
}

func TestResolveGitLabAuthor_ServerErrorIsReturned(t *testing.T) {
	ts, _ := notesServer(t, http.StatusInternalServerError)
	c := gitlabNotesClient{baseURL: ts.URL, token: "t", httpClient: ts.Client()}

	_, _, err := resolveGitLabAuthor(context.Background(), c, "", &cachedNotifierAuthor{})
	assert.Error(t, err)
}
