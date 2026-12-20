// These tests exercise question dismissal through the local dashboard API.
package chorus_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	genviewsrv "github.com/goadesign/chorus/gen/http/view/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDashboardDismissQuestions keeps the exact choices across replicas and
// leaves other viewers, message history, and unseen counts alone.
func TestDashboardDismissQuestions(t *testing.T) {
	c := newTestCluster(t, 2, nil)
	const swarm, viewer = "question-dismissal", "maria"
	first, second := c.replicas[0].httpServer.URL, c.replicas[1].httpServer.URL
	lead := c.newAgent(0, swarm, "lead")
	join := map[string]any{"channels": []string{"#review"}}
	lead.call("join", join)
	lead.send("#review", "@all Can we ship today?", 0)
	lead.send("#review", "@maria Should we follow up tomorrow?", 0)
	lead.send("#review", "Did this build pass?", 0)
	lead.call("send", map[string]any{"to": "@maria", "text": "Do you have another question?", "channel": "#review"})

	before, etag := scopedDashboardView(t, first, swarm, viewer, "", http.StatusOK)
	require.Empty(t, before.DismissedQuestions)
	require.NotNil(t, before.DismissedQuestions)
	_, visitorETag := scopedDashboardView(t, first, swarm, "visitor", "", http.StatusOK)
	view, unscopedETag := getView(t, first, swarm, "", 0, http.StatusOK)
	require.Len(t, view.Channels, 1)
	require.Len(t, view.Channels[0].Messages, 3)
	require.Len(t, view.Inboxes, 1)
	direct := view.Inboxes[0].Messages[0]
	require.Equal(t, "#review", *direct.Channel)
	channelQuestion := questionAt("#review", view.Channels[0].Messages[0].Position)
	directQuestion := questionAt("@maria", direct.Position)
	sendDismissQuestionRequest(t, first, swarm, viewer, http.StatusBadRequest,
		questionAt("@visitor", direct.Position))
	sendDismissQuestionRequest(t, first, swarm, viewer, http.StatusBadRequest,
		questionAt("#review", view.Channels[0].Messages[2].Position))
	sendDismissQuestionRequest(t, first, swarm, "lead", http.StatusConflict, channelQuestion)

	sendDismissQuestionRequest(t, second, swarm, viewer, http.StatusNoContent, directQuestion, channelQuestion)
	after, savedETag := scopedDashboardView(t, first, swarm, viewer, etag, http.StatusOK, "?wait=5")
	assert.Equal(t, before.Conversations, after.Conversations)
	assert.Equal(t, []*genviewsrv.QuestionPositionResponseBody{channelQuestion, directQuestion}, after.DismissedQuestions)
	getView(t, first, swarm, unscopedETag, 0, http.StatusNotModified)
	scopedDashboardView(t, first, swarm, "visitor", visitorETag, http.StatusNotModified)
	sendDismissQuestionRequest(t, first, swarm, viewer, http.StatusNoContent, channelQuestion, directQuestion)
	scopedDashboardView(t, second, swarm, viewer, savedETag, http.StatusNotModified)

	lead.call("leave", join)
	lead.call("join", join)
	replacement := lead.send("#review", "@all Can we ship the replacement?", 0)
	require.Equal(t, 1, replacement.seq, "the replacement reuses the old sequence number")
	sendDismissQuestionRequest(t, first, swarm, viewer, http.StatusNoContent, channelQuestion)
	current, _ := scopedDashboardView(t, first, swarm, viewer, "", http.StatusOK)
	assert.Equal(t, []*genviewsrv.QuestionPositionResponseBody{directQuestion}, current.DismissedQuestions)
}

// questionAt names a message position from the independently decoded history.
func questionAt(source string, position map[string]string) *genviewsrv.QuestionPositionResponseBody {
	return &genviewsrv.QuestionPositionResponseBody{
		Source: source,
		Position: &genviewsrv.MessagePositionResponseBody{
			Generation: position["generation"], Anchor: position["anchor"],
		},
	}
}

// sendDismissQuestionRequest submits exactly the references the viewer chose.
func sendDismissQuestionRequest(
	t *testing.T, base, swarm, viewer string, status int, questions ...*genviewsrv.QuestionPositionResponseBody,
) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"questions": questions})
	require.NoError(t, err)
	url := base + "/swarms/" + swarm + "/questions/dismiss"
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(raw))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Chorus-Viewer", viewer)
	res, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.Equal(t, status, res.StatusCode, string(body))
}
