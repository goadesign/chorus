// This file mounts Chorus HTTP routes and their request policies.
package chorus

import (
	"context"
	"fmt"
	"net/http"

	"github.com/goadesign/chorus/chorus/internal/caller"
	genagentnames "github.com/goadesign/chorus/gen/agent_names"
	genchorus "github.com/goadesign/chorus/gen/chorus"
	genagentnamessrv "github.com/goadesign/chorus/gen/http/agent_names/server"
	genviewsrv "github.com/goadesign/chorus/gen/http/view/server"
	genwatchsrv "github.com/goadesign/chorus/gen/http/watch/server"
	genmcpchorussrv "github.com/goadesign/chorus/gen/jsonrpc/mcp_chorus/server"
	genmcpchorus "github.com/goadesign/chorus/gen/mcp_chorus"
	genview "github.com/goadesign/chorus/gen/view"
	genwatch "github.com/goadesign/chorus/gen/watch"
	goahttp "goa.design/goa/v3/http"
)

// NewHTTPHandler mounts the generated Goa-AI MCP 2026-07-28 JSON-RPC server for
// svc at POST /mcp, the command-line watch service, the embedded dashboard and
// its local message API, and the GET /healthz probe. Callers serving the
// dashboard must include its own origin (for example http://localhost:9440) in
// origins. The dashboard API requires a loopback Host. Posting messages and
// viewing or acknowledging a person's unseen counts require a loopback peer.
func NewHTTPHandler(svc *Service, origins ...string) http.Handler {
	chorusEndpoints := genchorus.NewEndpoints(svc)
	mcpAdapter := genmcpchorus.NewMCPAdapter(chorusEndpoints, nil)
	mcpEndpoints := genmcpchorus.NewEndpoints(mcpAdapter)
	mcpEndpoints.ToolsCall = caller.MCP(mcpEndpoints.ToolsCall)
	mux := goahttp.NewMuxer()
	srv := genmcpchorussrv.New(
		mcpEndpoints,
		mux,
		goahttp.RequestDecoder,
		goahttp.ResponseEncoder,
		defaultErrorHandler,
		origins...,
	)
	srv.Use(caller.HTTP)
	genmcpchorussrv.Mount(mux, srv)
	watchSrv := genwatchsrv.New(
		genwatch.NewEndpoints(&watchService{svc: svc}),
		mux,
		watchRequestDecoder,
		goahttp.ResponseEncoder,
		defaultErrorHandler,
		nil,
	)
	watchSrv.Collect = caller.HTTP(watchSrv.Collect)
	watchSrv.ClaimWake = localDashboardPeer(caller.HTTP(watchSrv.ClaimWake))
	watchSrv.Use(watchOriginPolicy(origins))
	genwatchsrv.Mount(mux, watchSrv)
	nameSrv := genagentnamessrv.New(
		genagentnames.NewEndpoints(&nameService{svc: svc}),
		mux,
		goahttp.RequestDecoder,
		goahttp.ResponseEncoder,
		defaultErrorHandler,
		nil,
	)
	nameSrv.Rename = localDashboardPeer(caller.HTTP(nameSrv.Rename))
	nameSrv.Use(LocalOnly(origins...))
	genagentnamessrv.Mount(mux, nameSrv)
	viewSrv := genviewsrv.New(
		genview.NewEndpoints(&viewService{svc: svc}),
		mux,
		goahttp.RequestDecoder,
		goahttp.ResponseEncoder,
		dashboardErrorHandler,
		nil,
		terminalUpgrader{},
		nil,
	)
	viewSrv.Use(LocalOnly(origins...))
	viewSrv.Use(uiBuildStamp)
	viewSrv.View = localDashboardView(viewSrv.View)
	viewSrv.HerdrTeams = localAgentLauncher(viewSrv.HerdrTeams)
	viewSrv.AgentStartOptions = localAgentLauncher(viewSrv.AgentStartOptions)
	viewSrv.StartAgent = localAgentLauncher(viewSrv.StartAgent)
	viewSrv.AgentStart = localAgentLauncher(viewSrv.AgentStart)
	viewSrv.ShowAgentStart = localAgentLauncher(viewSrv.ShowAgentStart)
	viewSrv.PrepareAgentJoin = localAgentLauncher(caller.HTTP(viewSrv.PrepareAgentJoin))
	viewSrv.PostMessage = localDashboardPeer(viewSrv.PostMessage)
	viewSrv.CloseChannel = localDashboardPeer(viewSrv.CloseChannel)
	viewSrv.CancelChannelClose = localDashboardPeer(viewSrv.CancelChannelClose)
	viewSrv.RemoveChannelClosingMember = localDashboardPeer(viewSrv.RemoveChannelClosingMember)
	viewSrv.Seen = localDashboardPeer(viewSrv.Seen)
	viewSrv.DismissQuestions = localDashboardPeer(viewSrv.DismissQuestions)
	viewSrv.ObserveTerminal = localDashboardPeer(terminalObservationRequest(viewSrv.ObserveTerminal))
	genviewsrv.Mount(mux, viewSrv)
	mountUI(mux)
	mux.Handle(http.MethodGet, "/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Chorus-Version", genchorus.APIVersion)
		if err := svc.Ping(r.Context()); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprintf(w, "redis unreachable: %v\n", err)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	return mux
}

// defaultErrorHandler writes uncaught transport-level errors as HTTP 500 responses.
func defaultErrorHandler(_ context.Context, w http.ResponseWriter, err error) {
	http.Error(w, err.Error(), http.StatusInternalServerError)
}
