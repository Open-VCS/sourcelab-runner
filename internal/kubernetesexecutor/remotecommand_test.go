package kubernetesexecutor

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const fixtureUID = "12345678-abcd-4321-abcd-abcdeffedcba"

func TestV5UIDGatedExec(t *testing.T) {
	for _, mode := range []string{"complete", "bad uid", "old protocol", "no protocol", "redirect", "no ack", "early ack", "lost lease", "unexpected stderr", "remote error"} {
		t.Run(mode, func(t *testing.T) {
			var bytesReceived atomic.Int64
			var checked atomic.Int32
			const payload = "synthetic archived contents"
			const ack = "SOURCELAB-STAGED test-digest\n"
			sink := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("followed websocket redirect") }))
			defer sink.Close()
			c, _ := controllerFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/v1/namespaces/"+validConfig().Namespace+"/pods/sl-test-a/exec" ||
					r.Header.Get("Authorization") != "Bearer "+testToken {
					t.Error("unexpected API request")
				}
				q := r.URL.Query()
				if q.Get("container") != "workload" || q.Get("tty") != "false" || q.Get("stdin") != "true" ||
					!reflect.DeepEqual(q["command"], []string{gatePath, "receive-v1", "27", "test-digest"}) {
					t.Error("unexpected exec arguments")
				}
				if !reflect.DeepEqual(websocket.Subprotocols(r), []string{"v5.channel.k8s.io"}) {
					t.Error("attempted fallback protocol")
				}
				if mode == "redirect" {
					http.Redirect(w, r, sink.URL, http.StatusTemporaryRedirect)
					return
				}
				protocol := "v5.channel.k8s.io"
				if mode == "old protocol" {
					r.Header.Set("Sec-WebSocket-Protocol", "v4.channel.k8s.io")
					protocol = "v4.channel.k8s.io"
				}
				if mode == "no protocol" {
					protocol = ""
				}
				upgrader := websocket.Upgrader{Subprotocols: []string{protocol}}
				ws, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Errorf("upgrade: %v", err)
					return
				}
				defer ws.Close()
				_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
				_ = ws.SetWriteDeadline(time.Now().Add(3 * time.Second))
				if protocol != "v5.channel.k8s.io" {
					if _, _, err := ws.ReadMessage(); err == nil {
						t.Error("client sent a frame on unsupported protocol")
					}
					return
				}
				uid := fixtureUID
				if mode == "bad uid" {
					uid = "12345678-abcd-4321-abcd-abcdeffedcbb"
				}
				preamble := "SOURCELAB-POD-UID " + uid + "\n"
				if mode == "early ack" {
					preamble += ack
				}
				if mode == "unexpected stderr" {
					_ = ws.WriteMessage(websocket.BinaryMessage, append([]byte{2}, testToken...))
					return
				}
				if mode == "remote error" {
					_ = ws.WriteMessage(websocket.BinaryMessage, append([]byte{3}, []byte(fmt.Sprintf("{\"status\":\"Failure\",\"message\":%q}", testToken))...))
					_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
					return
				}
				_ = ws.WriteMessage(websocket.BinaryMessage, append([]byte{1}, preamble[:9]...))
				_ = ws.WriteMessage(websocket.BinaryMessage, append([]byte{1}, preamble[9:]...))
				var input bytes.Buffer
				for {
					_, frame, err := ws.ReadMessage()
					if err != nil {
						return
					}
					if bytes.Equal(frame, []byte{255, 0}) {
						break
					}
					if len(frame) < 1 || frame[0] != 0 {
						t.Error("wrong websocket channel for input")
						return
					}
					bytesReceived.Add(int64(len(frame) - 1))
					input.Write(frame[1:])
				}
				if mode != "complete" && mode != "no ack" {
					return
				}
				if input.String() != payload {
					t.Error("incorrect stdin payload")
				}
				if mode != "no ack" {
					_ = ws.WriteMessage(websocket.BinaryMessage, append([]byte{1}, ack...))
				}
				_ = ws.WriteMessage(websocket.BinaryMessage, append([]byte{3}, []byte("{\"status\":\"Success\"}")...))
				_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
			}))
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			meta := kubeMetadata{Namespace: validConfig().Namespace, Name: "sl-test-a", UID: fixtureUID}
			verify := func(context.Context) error {
				checked.Add(1)
				if mode == "lost lease" {
					return fmt.Errorf("lease denied: %s", testToken)
				}
				return nil
			}
			err := c.gateExec(ctx, meta, verify, strings.NewReader(payload), int64(len(payload)), ack, "receive-v1", "27", "test-digest")
			if mode == "complete" {
				if err != nil || checked.Load() != 1 || bytesReceived.Load() != int64(len(payload)) {
					t.Fatalf("complete exec: bytes=%d checked=%d err=%v", bytesReceived.Load(), checked.Load(), err)
				}
			} else {
				if err == nil || strings.Contains(err.Error(), testToken) {
					t.Fatalf("did not fail closed: %v", err)
				}
				if mode != "no ack" && bytesReceived.Load() != 0 {
					t.Fatalf("sent bytes before input conditions: %d", bytesReceived.Load())
				}
				if mode == "bad uid" && checked.Load() != 0 {
					t.Fatal("checked lease before Pod UID verification")
				}
			}
		})
	}
}
