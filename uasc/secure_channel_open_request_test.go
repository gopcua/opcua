package uasc

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uacp"
	"github.com/gopcua/opcua/uapolicy"
	"github.com/stretchr/testify/require"
)

// TestClientIgnoresOpenSecureChannelRequestFromTheServer verifies that an
// OpenSecureChannelRequest sent to a client SecureChannel, as an OPN while
// the channel opens or as a MSG after it is open, leaves the caller's
// *Config unchanged. Only a server handles that request.
//
// On a None channel anyone on the path can send it. The client passes the
// same *Config to every dial, so a request that set SecurityMode to
// SignAndEncrypt on a None config would make every later dial fail
// NewSecureChannel's policy/mode check.
func TestClientIgnoresOpenSecureChannelRequestFromTheServer(t *testing.T) {
	for _, tt := range []struct {
		name      string
		afterOpen bool
	}{
		{name: "OPN while opening", afterOpen: false},
		{name: "MSG after open", afterOpen: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer ln.Close()
			endpoint := "opc.tcp://" + ln.Addr().String()

			cfg := &Config{
				SecurityPolicyURI: ua.SecurityPolicyURINone,
				SecurityMode:      ua.MessageSecurityModeNone,
				RequestTimeout:    3 * time.Second,
				Lifetime:          3600000,
			}
			before := *cfg
			served := opnRequestTestServer(t, ln, tt.afterOpen)

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			conn, err := uacp.Dial(ctx, endpoint)
			require.NoError(t, err)
			defer conn.Close()
			sc, err := NewSecureChannel(endpoint, conn, cfg, make(chan error, 8))
			require.NoError(t, err)
			defer sc.Close()
			_ = sc.Open(ctx) // the contract is the *Config, not whether this channel survives

			require.NoError(t, <-served, "fake server")
			require.Equal(t, before.SecurityPolicyURI, cfg.SecurityPolicyURI, "SecurityPolicyURI")
			require.Equal(t, before.SecurityMode, cfg.SecurityMode, "SecurityMode")
			require.Equal(t, before.Lifetime, cfg.Lifetime, "Lifetime")
		})
	}
}

// opnRequestTestServer accepts one connection on a None channel, answers the
// Hello and the client's OPN, and sends the client an OpenSecureChannelRequest
// asking for SignAndEncrypt and a lifetime of 1: before its OPN response, or
// after it as a MSG. It returns once the client had time to process it.
func opnRequestTestServer(t *testing.T, ln net.Listener, afterOpen bool) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		done <- func() error {
			c, err := ln.Accept()
			if err != nil {
				return err
			}
			ack := &uacp.Acknowledge{ReceiveBufSize: 0xffff, SendBufSize: 0xffff, MaxMessageSize: 2 * uacp.MB, MaxChunkCount: uacp.DefaultMaxChunkCount}
			srv, err := uacp.NewConn(c.(*net.TCPConn), ack)
			if err != nil {
				return err
			}
			t.Cleanup(func() { srv.Close() })
			if _, err := srv.Receive(); err != nil {
				return err
			}
			if err := srv.Send("ACKF", ack); err != nil {
				return err
			}
			b, err := srv.Receive()
			if err != nil {
				return err
			}
			chunk := new(MessageChunk)
			if _, err := chunk.Decode(b); err != nil {
				return err
			}
			sh := new(SequenceHeader)
			if _, err := sh.Decode(chunk.Data); err != nil {
				return err
			}

			algo, err := uapolicy.Asymmetric(ua.SecurityPolicyURINone, nil, nil)
			if err != nil {
				return err
			}
			inst := &channelInstance{sc: &SecureChannel{cfg: &Config{SecurityPolicyURI: ua.SecurityPolicyURINone, SecurityMode: ua.MessageSecurityModeNone}}, algo: algo}
			seq := uint32(1)
			send := func(hdr *MessageHeader, typeID uint16, svc interface{}) error {
				m := &Message{MessageHeader: hdr, TypeID: ua.NewFourByteExpandedNodeID(0, typeID), Service: svc}
				out, err := m.Encode()
				if err != nil {
					return err
				}
				if out, err = inst.signAndEncrypt(m, out); err != nil {
					return err
				}
				seq++
				_, err = srv.Write(out)
				return err
			}
			sendRequest := func(msgType string) error {
				hdr := &MessageHeader{Header: NewHeader(msgType, ChunkTypeFinal, 7), SequenceHeader: NewSequenceHeader(seq, 99)}
				if msgType == MessageTypeOpenSecureChannel {
					hdr.AsymmetricSecurityHeader = NewAsymmetricSecurityHeader(ua.SecurityPolicyURINone, nil, nil)
				} else {
					hdr.SymmetricSecurityHeader = NewSymmetricSecurityHeader(1)
				}
				return send(hdr, id.OpenSecureChannelRequest_Encoding_DefaultBinary, &ua.OpenSecureChannelRequest{
					RequestHeader:     &ua.RequestHeader{AuthenticationToken: ua.NewTwoByteNodeID(0), Timestamp: time.Now(), AdditionalHeader: ua.NewExtensionObject(nil)},
					RequestType:       ua.SecurityTokenRequestTypeIssue,
					SecurityMode:      ua.MessageSecurityModeSignAndEncrypt,
					RequestedLifetime: 1,
					ClientNonce:       []byte{},
				})
			}

			if !afterOpen {
				if err := sendRequest(MessageTypeOpenSecureChannel); err != nil {
					return err
				}
				time.Sleep(200 * time.Millisecond)
			}
			err = send(&MessageHeader{
				Header:                   NewHeader(MessageTypeOpenSecureChannel, ChunkTypeFinal, 7),
				AsymmetricSecurityHeader: NewAsymmetricSecurityHeader(ua.SecurityPolicyURINone, nil, nil),
				SequenceHeader:           NewSequenceHeader(seq, sh.RequestID),
			}, id.OpenSecureChannelResponse_Encoding_DefaultBinary, &ua.OpenSecureChannelResponse{
				ResponseHeader: &ua.ResponseHeader{Timestamp: time.Now(), RequestHandle: sh.RequestID, ServiceDiagnostics: &ua.DiagnosticInfo{}, StringTable: []string{}, AdditionalHeader: ua.NewExtensionObject(nil), ServiceResult: ua.StatusOK},
				SecurityToken:  &ua.ChannelSecurityToken{ChannelID: 7, TokenID: 1, CreatedAt: time.Now(), RevisedLifetime: 3600000},
				ServerNonce:    []byte{},
			})
			if err != nil {
				return err
			}
			if afterOpen {
				time.Sleep(200 * time.Millisecond)
				if err := sendRequest(MessageTypeMessage); err != nil {
					return err
				}
			}
			time.Sleep(500 * time.Millisecond)
			return nil
		}()
	}()
	return done
}
