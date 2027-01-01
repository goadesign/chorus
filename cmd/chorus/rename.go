// This file changes an agent name through the local Chorus server.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/goadesign/chorus/chorus"
	genagentnames "github.com/goadesign/chorus/gen/agent_names"
	genagentnamesclient "github.com/goadesign/chorus/gen/http/agent_names/client"
	goahttp "goa.design/goa/v3/http"
)

// runRename sends one command to the local daemon and prints the name it saved.
func runRename(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("chorus rename", flag.ContinueOnError)
	addr := fs.String("addr", defaultListenAddr, "Chorus HTTP listen address")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		return errors.New("usage: chorus rename [-addr address] CURRENT NEW")
	}
	current := strings.TrimPrefix(fs.Arg(0), "@")
	requested := strings.TrimPrefix(fs.Arg(1), "@")
	baseURL, err := clientBaseURL(fs, *addr)
	if err != nil {
		return err
	}
	server, err := url.Parse(baseURL)
	if err != nil {
		return fmt.Errorf("parse chorus address %q: %w", baseURL, err)
	}
	if !chorus.IsLoopbackHost(server.Host) {
		return errors.New("chorus rename requires a local Chorus server")
	}
	client := genagentnamesclient.NewClient(server.Scheme, server.Host, &http.Client{
		Timeout:   10 * time.Second,
		Transport: terminalClaimTransport{http.DefaultTransport},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, goahttp.RequestEncoder, goahttp.ResponseDecoder, false)
	payload := &genagentnames.RenamePayload{Current: current, NewName: requested}
	if thread := localConversationID(); thread != "" {
		payload.ThreadID = &thread
	}
	result, err := client.Rename()(context.Background(), payload)
	if err != nil {
		return fmt.Errorf("rename agent: %w", err)
	}
	name := result.(*genagentnames.RenameResult).Name
	if name == current {
		_, err = fmt.Fprintf(out, "You are @%s.\n", name)
	} else {
		_, err = fmt.Fprintf(out, "You are now @%s. Messages sent to @%s still reach you.\n", name, current)
	}
	return err
}
