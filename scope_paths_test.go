package phonezoom

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"testing"

	"github.com/CharitonMedia/togavsu-phone-zoom/internal/zoom"
)

// Guard the scope list against every REST path constructed by the client.
func TestZoomRESTPathsHaveScopes(t *testing.T) {
	source, err := parser.ParseFile(token.NewFileSet(), "client.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	expected := map[string]string{
		"/phone/voice_mails/":                   "phone:read:voicemail:admin",
		"/phone/recording_transcript/download/": "phone:read:recording_transcript:admin",
		"/users//meetings":                      "meeting:write:meeting:admin",
		"/phone/call_history?":                  "phone:read:list_call_logs:admin",
		"/users?":                               "user:read:list_users:admin",
		"/meetings//recordings":                 "cloud_recording:read:meeting_transcript:admin",
		"/meetings//meeting_summary":            "meeting:read:summary:admin",
	}
	scopes := map[string]bool{}
	for _, scope := range zoom.AdminScopes {
		scopes[scope] = true
	}
	seen := map[string]bool{}
	ast.Inspect(source, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || (sel.Sel.Name != "zoomJSON" && sel.Sel.Name != "zoomDo") {
			return true
		}
		var path strings.Builder
		ast.Inspect(call.Args[2], func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				v, _ := strconv.Unquote(lit.Value)
				path.WriteString(v)
			}
			return true
		})
		p := path.String()
		if p == "" {
			return true
		} // zoomJSON delegates its apiPath to zoomDo.
		scope, ok := expected[p]
		if !ok || !scopes[scope] {
			t.Errorf("unscoped REST path %s", p)
		}
		seen[p] = true
		return true
	})
	for path := range expected {
		if !seen[path] {
			t.Errorf("scope mapping has no client call: %s", path)
		}
	}
	// Audio URLs are stored privately rather than constructed as REST paths.
	scopes["phone:read:call_recording:admin"] = false
	for _, scope := range expected {
		scopes[scope] = false
	}
	for scope, unused := range scopes {
		if unused {
			t.Errorf("unused Zoom scope %s", scope)
		}
	}
}

// Guard the texting scopes against every REST path sms.go constructs (PRD 9.2:
// SMS scopes beside the call scopes, nothing asked for that isn't used).
func TestZoomSMSPathsHaveSMSScopes(t *testing.T) {
	source, err := parser.ParseFile(token.NewFileSet(), "sms.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	expected := map[string]string{
		"/phone/numbers?":     "phone:read:list_numbers:admin",
		"/phone/sms/messages": "phone:write:sms_message:admin",
	}
	scopes := map[string]bool{}
	for _, scope := range zoom.SMSScopes {
		scopes[scope] = true
	}
	seen := map[string]bool{}
	ast.Inspect(source, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || (sel.Sel.Name != "zoomJSON" && sel.Sel.Name != "zoomDo") {
			return true
		}
		var path strings.Builder
		ast.Inspect(call.Args[2], func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				v, _ := strconv.Unquote(lit.Value)
				path.WriteString(v)
			}
			return true
		})
		p := path.String()
		scope, ok := expected[p]
		if !ok || !scopes[scope] {
			t.Errorf("unscoped texting REST path %s", p)
		}
		seen[p] = true
		return true
	})
	for path := range expected {
		if !seen[path] {
			t.Errorf("texting scope mapping has no call: %s", path)
		}
	}
	// Received attachments are read from Zoom's download address, not a REST path.
	scopes["phone:read:sms_message:admin"] = false
	for _, scope := range expected {
		scopes[scope] = false
	}
	for scope, unused := range scopes {
		if unused {
			t.Errorf("unused Zoom texting scope %s", scope)
		}
	}
	for _, s := range zoom.SMSScopes {
		for _, call := range zoom.AdminScopes {
			if s == call {
				t.Errorf("texting scope %s duplicates a call scope", s)
			}
		}
	}
}
