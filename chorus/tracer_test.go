// This file gives integration tests a way to inspect spans without changing
// the process-wide OpenTelemetry provider.
package chorus

import "go.opentelemetry.io/otel/trace"

// WithTestTracer supplies a test recorder to one service.
func WithTestTracer(tracer trace.Tracer) Option {
	return func(s *Service) {
		s.tracer = tracer
	}
}
