// This file records the outcome of each Chorus tool call.
package chorus

import (
	"context"
	"errors"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const (
	// instrumentationName is the OpenTelemetry tracer name for Chorus.
	instrumentationName = "goa.design/chorus"
)

// startToolSpan starts an OpenTelemetry span annotated with the swarm, agent,
// and tool name.
func startToolSpan(
	ctx context.Context,
	tracer trace.Tracer,
	tool string,
	swarm string,
	agent string,
) (context.Context, trace.Span) {
	return tracer.Start(
		ctx,
		"chorus."+tool,
		trace.WithAttributes(
			attribute.String("chorus.swarm", swarm),
			attribute.String("chorus.agent", agent),
			attribute.String("chorus.tool", tool),
		),
	)
}

// finishSpan records err on span if non-nil and not a context cancellation or
// caller input validation error, ending the span.
func finishSpan(span trace.Span, err error) {
	if err != nil &&
		!errors.Is(err, context.Canceled) &&
		!errors.Is(err, errPinRequiresChannel) &&
		!errors.Is(err, errInvalidCallerState) {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}
