// Tests of how stored stream entries are decoded, which only package-internal
// code can call without a server.
package chorus

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"goa.design/pulse/streaming"
)

// TestUndecodableStoredEntryIsCountedAndTraced verifies what storedMessages
// does with an entry whose payload is not a message: the entry is left out of
// the result and counted, the caller's span records it with its target, and
// the call succeeds without marking that span as failed.
func TestUndecodableStoredEntryIsCountedAndTraced(t *testing.T) {
	_, span := noop.NewTracerProvider().Tracer("test").Start(t.Context(), "who")
	recorded := &terminalFailureSpan{Span: span}
	ctx := trace.ContextWithSpan(t.Context(), recorded)

	// The zero entry has an empty payload, which is not a message.
	msgs, undecoded, err := storedMessages(ctx, []streaming.SnapshotEvent{{}}, "#work")
	require.NoError(t, err)
	assert.Empty(t, msgs)
	assert.Equal(t, 1, undecoded)
	require.Error(t, recorded.err)
	assert.Contains(t, recorded.err.Error(), "in #work: ")
	assert.Equal(t, codes.Unset, recorded.code)
}
