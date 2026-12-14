package lsp

import (
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

// Unlike the standard test client this peer only answers server requests
// explicitly, so it can leave an applyEdit outstanding during shutdown.
func interactivePeer(t *testing.T) (*Transport, <-chan error) {
	t.Helper()
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = false
	opts.CostEstimationEnabled = false
	srv, err := NewServer(ServerOptions{DefaultLSPOptions: opts})
	require.NoError(t, err)
	client, server := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
		_ = srv.Close()
	})
	require.NoError(t, client.SetDeadline(time.Now().Add(15*time.Second)))
	done := make(chan error, 1)
	go func() { done <- srv.Serve(t.Context(), server, server) }()
	return NewTransport(client, client), done
}

func readPeerMessage(t *testing.T, peer *Transport) RPCMessage {
	t.Helper()
	data, err := peer.ReadFrame()
	require.NoError(t, err)
	var msg RPCMessage
	require.NoError(t, json.Unmarshal(data, &msg))
	return msg
}

func TestShutdownReleasesUnansweredApplyEdit(t *testing.T) {
	peer, done := interactivePeer(t)
	require.NoError(t, peer.WriteFrame([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"capabilities":{"workspace":{"applyEdit":true}}}}`)))
	init := readPeerMessage(t, peer)
	require.Nil(t, init.Error)
	require.Equal(t, "1", string(init.ID))
	require.NoError(t, peer.SendNotification("initialized", nil))
	require.NoError(t, peer.WriteFrame([]byte(`{"jsonrpc":"2.0","method":"textDocument/didOpen","params":{"textDocument":{"uri":"untitled:shutdown.sql","version":1,"text":"SELECT COUNT(1) AS n FROM t\n"}}}`)))
	require.NoError(t, peer.WriteFrame([]byte(`{"jsonrpc":"2.0","id":2,"method":"workspace/executeCommand","params":{"command":"bqpls.applyFixAll","arguments":["untitled:shutdown.sql"]}}`)))
	for {
		msg := readPeerMessage(t, peer)
		if msg.Method == "workspace/applyEdit" {
			require.NotEmpty(t, msg.ID)
			break
		}
		require.NotEmpty(t, msg.Method, "command completed without requesting an edit")
	}

	require.NoError(t, peer.WriteFrame([]byte(`{"jsonrpc":"2.0","id":3,"method":"shutdown"}`)))
	var workerReplied bool
	for {
		msg := readPeerMessage(t, peer)
		switch string(msg.ID) {
		case "2":
			require.NotNil(t, msg.Error)
			workerReplied = true
		case "3":
			require.True(t, workerReplied)
			require.Nil(t, msg.Error)
			require.JSONEq(t, "null", string(msg.Result))
			require.NoError(t, peer.SendNotification("exit", nil))
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(10 * time.Second):
				t.Fatal("server did not exit after shutdown")
			}
			return
		}
	}
}

func TestRequestIDWireBudget(t *testing.T) {
	peer, _ := interactivePeer(t)
	request := func(version, id string) RPCMessage {
		t.Helper()
		require.NoError(t, peer.WriteFrame([]byte(`{"jsonrpc":"`+version+`","method":"shutdown","id":`+id+`}`)))
		return readPeerMessage(t, peer)
	}
	// Raw '<' expands to six bytes when echoed by encoding/json.
	value := strings.Repeat("<", maxRPCIDBytes-2)
	msg := request("2.0", `"`+value+`"`)
	require.NotNil(t, msg.Error)
	require.Equal(t, ErrCodeServerNotInitialized, msg.Error.Code)
	require.Less(t, len(msg.ID), 1<<20)
	var echoed string
	require.NoError(t, json.Unmarshal(msg.ID, &echoed))
	require.Equal(t, value, echoed)
	for _, version := range []string{"2.0", "1.0"} {
		for _, id := range []string{`"` + value + `<"`, strings.Repeat("1", maxRPCIDBytes+1)} {
			msg = request(version, id)
			require.Equal(t, "null", string(msg.ID))
			require.NotNil(t, msg.Error)
			require.Equal(t, ErrCodeInvalidRequest, msg.Error.Code)
			require.Contains(t, msg.Error.Message, "limit")
		}
	}
}
