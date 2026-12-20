// These tests check how the desktop listing identifies launch destinations.
package main

import (
	"path/filepath"
	"testing"

	"github.com/goadesign/chorus/chorus/hcdriver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHerdrTeamsKeepTabTitles checks that two tabs in one checkout retain
// their own title and subscribed terminal, including when a title is empty.
func TestHerdrTeamsKeepTabTitles(t *testing.T) {
	app := filepath.Join(t.TempDir(), "herdr-app")
	writeExecutable(t, app, []byte(`#!/bin/sh
[ "$1" = ls ] || exit 1
cat <<'JSON'
{"spaces":[{"id":"local","name":"Work","machine":null,"tabs":[
  {"id":"writing","name":"Writing","terminals":[{"terminal":"t1"}]},
  {"id":"review","name":"","terminals":[{"terminal":"t2"}]}
]}]}
JSON
`))
	launcher := &herdrAgentLauncher{command: app}
	teams, err := launcher.Teams(t.Context(), []hcdriver.Terminal{
		{Address: "t1", CWD: "/example/reports", Labels: map[string]string{"chorus.handle": "builder"}},
		{Address: "t2", CWD: "/example/reports", Labels: map[string]string{"chorus.handle": "reviewer"}},
	})
	require.NoError(t, err)
	require.Len(t, teams, 2)
	assert.Equal(t, "writing", teams[0].Tab)
	assert.Equal(t, "Writing", teams[0].TabName)
	assert.Equal(t, "builder", teams[0].Member)
	assert.Equal(t, "review", teams[1].Tab)
	assert.Empty(t, teams[1].TabName)
	assert.Equal(t, "reviewer", teams[1].Member)
	assert.NotEqual(t, teams[0].ID(), teams[1].ID())
}
