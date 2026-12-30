package xray

import (
	"context"
	"testing"

	"github.com/xtls/xray-core/app/proxyman/command"
	"github.com/xtls/xray-core/proxy/shadowsocks"
	"github.com/xtls/xray-core/proxy/shadowsocks_2022"
	"google.golang.org/grpc"
)

// Capture the real serialized operation without opening a socket or using a
// running core. The legacy and 2022 handlers expect different message types.
type accountRecorder struct {
	command.HandlerServiceClient
	requests []*command.AlterInboundRequest
}

func (r *accountRecorder) AlterInbound(_ context.Context, req *command.AlterInboundRequest, _ ...grpc.CallOption) (*command.AlterInboundResponse, error) {
	r.requests = append(r.requests, req)
	return &command.AlterInboundResponse{}, nil
}

func TestAddUserPreservesShadowsocksAccountType(t *testing.T) {
	for _, tc := range []struct {
		method string
		legacy shadowsocks.CipherType
	}{
		{"chacha20-poly1305", shadowsocks.CipherType_CHACHA20_POLY1305},
		{"chacha20-ietf-poly1305", shadowsocks.CipherType_CHACHA20_POLY1305},
		{"xchacha20-poly1305", shadowsocks.CipherType_XCHACHA20_POLY1305},
		{"xchacha20-ietf-poly1305", shadowsocks.CipherType_XCHACHA20_POLY1305},
		{"2022-blake3-aes-128-gcm", shadowsocks.CipherType_UNKNOWN},
		{"2022-blake3-aes-256-gcm", shadowsocks.CipherType_UNKNOWN},
		{"2022-blake3-chacha20-poly1305", shadowsocks.CipherType_UNKNOWN},
	} {
		t.Run(tc.method, func(t *testing.T) {
			r := new(accountRecorder)
			var handler command.HandlerServiceClient = r
			api := XrayAPI{HandlerServiceClient: &handler, isConnected: true}
			const sample = "synthetic-account"
			if err := api.AddUser("shadowsocks", "fixture-in", map[string]any{"email": "fixture", "password": sample, "cipher": tc.method}); err != nil {
				t.Fatal(err)
			}
			if len(r.requests) != 1 || r.requests[0].Tag != "fixture-in" {
				t.Fatal("expected exactly one update for the selected inbound")
			}
			msg, err := r.requests[0].Operation.GetInstance()
			op, ok := msg.(*command.AddUserOperation)
			if err != nil || !ok || op.User == nil || op.User.Email != "fixture" || op.User.Account == nil {
				t.Fatalf("invalid operation %T, error %v", msg, err)
			}
			account, err := op.User.Account.GetInstance()
			if err != nil {
				t.Fatal(err)
			}
			if tc.legacy == shadowsocks.CipherType_UNKNOWN {
				got, ok := account.(*shadowsocks_2022.ServerConfig)
				if !ok || got.Email != "fixture" || got.Key != sample {
					t.Fatalf("wrong 2022 account: %T", account)
				}
				return
			}
			got, ok := account.(*shadowsocks.Account)
			if !ok || got.CipherType != tc.legacy || got.Password != sample {
				t.Fatalf("wrong legacy account: %T", account)
			}
		})
	}
}
