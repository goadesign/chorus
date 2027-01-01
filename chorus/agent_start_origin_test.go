// This file checks which saved registration one Add agent attempt may claim.
package chorus

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestLaunchedByTiesARegistrationToItsAttempt covers a name Chorus issued,
// and an agent started before Chorus issued names, whose handle is its attempt.
func TestLaunchedByTiesARegistrationToItsAttempt(t *testing.T) {
	const attempt, other = "abcdefghijklmnopqrstuvwxyz", "bcdefghijklmnopqrstuvwxyz2"
	for _, tc := range []struct {
		name, saved, handle string
		want                bool
	}{
		{"issued name", attempt, "peer-3", true},
		{"another attempt's issued name", other, "peer-3", false},
		{"another attempt under the old spelling", other, "peer-" + attempt, false},
		{"started before names were issued", "", "peer-" + attempt, true},
		{"old registration under another name", "", "peer-3", false},
	} {
		origin := registrationOrigin{LaunchAttempt: tc.saved}
		assert.Equal(t, tc.want, origin.launchedBy(attempt, tc.handle), tc.name)
	}
}
