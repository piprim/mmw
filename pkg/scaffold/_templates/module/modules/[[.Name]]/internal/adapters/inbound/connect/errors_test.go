package connect

import (
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"[[.PlatformPath]]/pkg/platform"
	[[.Name]]def "[[.ContractsPath]]/go/application/[[.Name]]"
)

func TestConnectErrorFrom(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantCode connect.Code
	}{
		{"NotFound", &platform.DomainError{Code: platform.ErrorCode([[.Name]]def.ErrorCodeNotFound), Message: "x"}, connect.CodeNotFound},
		{"InvalidID", &platform.DomainError{Code: platform.ErrorCode([[.Name]]def.ErrorCodeInvalidID), Message: "x"}, connect.CodeInvalidArgument},
		{"GatewayUnavailable", &platform.DomainError{Code: platform.ErrorCode([[.Name]]def.ErrorCodeGatewayUnavailable), Message: "x"}, connect.CodeUnavailable},
		{"InvalidLabel", &platform.DomainError{Code: platform.ErrorCode([[.Name]]def.ErrorCodeInvalidLabel), Message: "x"}, connect.CodeInvalidArgument},
		{"unknown domain code is internal", &platform.DomainError{Code: 9999, Message: "x"}, connect.CodeInternal},
		{"non-domain error is internal", errors.New("db connection refused"), connect.CodeInternal},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := connectErrorFrom(tc.err).Code(); got != tc.wantCode {
				t.Errorf("Code() = %v, want %v", got, tc.wantCode)
			}
		})
	}

	t.Run("an unmapped code keeps its number in the cause", func(t *testing.T) {
		cause := connectErrorFrom(&platform.DomainError{Code: 9999, Message: "boom"}).Unwrap()
		if cause == nil || !strings.Contains(cause.Error(), "unmapped domain error code 9999") {
			t.Errorf("Unwrap() = %v, want the unmapped code 9999", cause)
		}
		if domainErr, ok := errors.AsType[*platform.DomainError](cause); !ok || domainErr.Code != 9999 {
			t.Errorf("the cause does not wrap the domain error with code 9999: %v", cause)
		}
	})

	t.Run("a domain error carries a detail", func(t *testing.T) {
		result := connectErrorFrom(&platform.DomainError{Code: platform.ErrorCode([[.Name]]def.ErrorCodeInvalidLabel), Message: "x"})
		if len(result.Details()) == 0 {
			t.Error("expected at least one error detail")
		}
	})
}
