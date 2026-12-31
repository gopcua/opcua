package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"testing"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/ua"
)

func TestBrowse(t *testing.T) {
	ctx := context.Background()

	// start the server
	endpoint := startBrowseServer(t)

	// prepare the client
	c, err := opcua.NewClient(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)

	// browse the nodes
	nodeList, err := browse(
		ctx,
		c.Node(ua.MustParseNodeID("i=84")),
		"",
		maxDepth-3, // faster test with reduced depth
	)
	if err != nil {
		t.Fatal(err)
	}

	// ensure that the TestVar1 node was found
	found := false
	for _, n := range nodeList {
		if n.BrowseName == "TestVar1" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("TestVar1 not found in nodeList: %v", nodeList)
	}
}

// startBrowseServer starts the example server on a port the kernel picks
// and returns its endpoint URL. A fixed port such as 4840 collides with
// other packages that go test runs in parallel (tests/go binds 4840).
// server.New fixes the address from its first endpoint, so a port taken
// between the probe and Start is retried on a fresh one.
func startBrowseServer(t *testing.T) string {
	t.Helper()

	const attempts = 5
	for range attempts {
		port, err := freeTCPPort()
		if err != nil {
			t.Fatal(err)
		}

		s := server.New(
			server.EndPoint("127.0.0.1", port),
		)
		populateServer(s)
		if err := s.Start(context.Background()); err != nil {
			t.Logf("server did not start on port %d, retrying: %v", port, err)
			continue
		}
		t.Cleanup(func() { _ = s.Close() })
		return fmt.Sprintf("opc.tcp://127.0.0.1:%d", port)
	}

	t.Fatal("no free port survived long enough to start the server")
	return ""
}

func freeTCPPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		return 0, err
	}
	return port, nil
}

func populateServer(s *server.Server) {
	// When the server is created, it will automatically create namespace 0 and populate it with
	// the core opc ua nodes.

	// add the namespaces to the server, and add a reference to them (otherwise browsing will not find it).
	// here we are choosing to add the namespaces to the root/object folder
	// to do this we first need to get the root namespace object folder so we
	// get the object node
	root_ns, _ := s.Namespace(0)
	root_obj_node := root_ns.Objects()

	// Now we'll add a node namespace.
	nodeNS := server.NewNodeNameSpace(s, "NodeNamespace")
	log.Printf("Node Namespace added at index %d", nodeNS.ID())

	// add the reference for this namespace's root object folder to the server's root object folder
	// but you can add a reference to whatever node(s) you need
	nns_obj := nodeNS.Objects()
	root_obj_node.AddRef(nns_obj, id.HasComponent, true)

	// Create some nodes for it.  Here we are usin gthe AddNewVariableNode utility function to create a new variable node
	// with an integer node ID that is automatically assigned. (ns=<namespace id>,s=<auto assigned>)
	// be sure to add the reference to the node somewhere if desired, or clients won't be able to browse it.
	var1 := nodeNS.AddNewVariableNode("TestVar1", float32(123.45))
	nns_obj.AddRef(var1, id.HasComponent, true)
}
