package server

import (
	"testing"

	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

// A server without EnableSecurity has no endpoints. FindServers must still
// describe the server itself.
func TestFindServersWithoutEndpoints(t *testing.T) {
	srv := New(EndPoint("localhost", 4840), ServerName("no-security"))
	require.Empty(t, srv.Endpoints())
	ds := &DiscoveryService{srv: srv}

	resp, err := ds.FindServers(nil, &ua.FindServersRequest{RequestHeader: &ua.RequestHeader{}}, 0)
	require.NoError(t, err)
	fs, ok := resp.(*ua.FindServersResponse)
	require.True(t, ok, "expected *ua.FindServersResponse, got %T", resp)
	require.Len(t, fs.Servers, 1)
	require.Equal(t, "no-security", fs.Servers[0].ApplicationName.Text)
	require.Equal(t, ua.ApplicationTypeServer, fs.Servers[0].ApplicationType)
	require.Equal(t, "urn:github.com:gopcua:server", fs.Servers[0].ProductURI)
	require.Equal(t, []string{"opc.tcp://localhost:4840"}, fs.Servers[0].DiscoveryURLs)
}
