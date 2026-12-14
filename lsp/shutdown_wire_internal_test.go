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
