// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/api/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/cubelog"
)

const (
	terminalContainerRunning      = 1
	terminalWebsocketReadTimeout  = 90 * time.Second
	terminalWebsocketWriteTimeout = 30 * time.Second
	terminalCleanupWaitTimeout    = 12 * time.Second
	terminalOperatorHeader        = "X-Cube-Terminal-Operator"
	terminalConnectionLostMessage = "terminal connection lost; reconnect to try again"
)

var terminalUpgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
	CheckOrigin:     terminalOriginAllowed,
}

func terminalOriginAllowed(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return false
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Host == "" {
		return false
	}
	return strings.EqualFold(parsed.Host, r.Host)
}

type terminalWSControlFrame struct {
	Type      string `json:"type"`
	Rows      uint32 `json:"rows,omitempty"`
	Cols      uint32 `json:"cols,omitempty"`
	Message   string `json:"message,omitempty"`
	ExitCode  int32  `json:"exitCode,omitempty"`
	SessionID string `json:"sessionID,omitempty"`
}

func handleTerminalAction(w http.ResponseWriter, r *http.Request, rt *CubeLog.RequestTrace) {
	if r.Method != http.MethodGet {
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}
	query := r.URL.Query()
	requestID := strings.TrimSpace(query.Get("request_id"))
	if requestID == "" {
		requestID = uuid.NewString()
	}
	sandboxID := strings.TrimSpace(query.Get("sandbox_id"))
	containerID := strings.TrimSpace(query.Get("container_id"))
	sessionID := strings.TrimSpace(query.Get("session_id"))
	if sessionID == "" {
		sessionID = uuid.NewString()
	}
	instanceType := strings.TrimSpace(query.Get("instance_type"))
	if instanceType == "" {
		instanceType = cubebox.InstanceType_cubebox.String()
	}
	rows := parseTerminalUint32(query.Get("rows"), 24)
	cols := parseTerminalUint32(query.Get("cols"), 80)

	rt.RequestID = requestID
	rt.InstanceID = sandboxID
	rt.ContainerID = containerID
	rt.InstanceType = instanceType
	ctx := log.WithLogger(r.Context(), log.G(r.Context()).WithFields(map[string]any{
		"RequestId":    requestID,
		"InstanceId":   sandboxID,
		"ContainerId":  containerID,
		"SessionId":    sessionID,
		"InstanceType": instanceType,
	}))
	operator := terminalAuditOperator(ctx, r.Header.Get(terminalOperatorHeader))

	if sandboxID == "" {
		rt.RetCode = int64(errorcode.ErrorCode_MasterParamsError)
		http.Error(w, "sandbox_id is required", http.StatusBadRequest)
		return
	}

	_, container, hostIP, err := resolveTerminalTarget(ctx, requestID, sandboxID, containerID, instanceType)
	if err != nil {
		rt.RetCode = int64(errorcode.ErrorCode_MasterParamsError)
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	containerID = container.ContainerID
	rt.ContainerID = containerID

	conn, err := terminalUpgrader.Upgrade(w, r, nil)
	if err != nil {
		rt.RetCode = int64(errorcode.ErrorCode_ReqCubeAPIFailed)
		return
	}
	defer conn.Close()
	writeMu := &sync.Mutex{}

	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	terminalStream, err := cubelet.Terminal(streamCtx, cubelet.GetCubeletAddr(hostIP))
	if err != nil {
		rt.RetCode = int64(errorcode.ErrorCode_ReqCubeAPIFailed)
		log.G(ctx).Warnf("terminal stream open failed: %v", err)
		_ = writeTerminalControl(conn, writeMu, terminalWSControlFrame{Type: "error", Message: "failed to open terminal stream", SessionID: sessionID})
		return
	}
	defer terminalStream.Close()
	defer terminalStream.CloseSend()

	if err := terminalStream.Send(&cubebox.TerminalFrame{
		Type:        cubebox.TerminalFrame_INIT,
		RequestID:   requestID,
		SandboxId:   sandboxID,
		ContainerId: containerID,
		SessionId:   sessionID,
		Rows:        rows,
		Cols:        cols,
	}); err != nil {
		rt.RetCode = int64(errorcode.ErrorCode_ReqCubeAPIFailed)
		log.G(ctx).Warnf("terminal init failed: %v", err)
		_ = writeTerminalControl(conn, writeMu, terminalWSControlFrame{Type: "error", Message: "failed to initialize terminal stream", SessionID: sessionID})
		return
	}

	logTerminalAudit(ctx, "terminal.opened", requestID, sessionID, sandboxID, containerID, operator, r.RemoteAddr, "")
	closeReason := "normal"
	defer func() {
		logTerminalAudit(ctx, "terminal.closed", requestID, sessionID, sandboxID, containerID, operator, r.RemoteAddr, closeReason)
	}()

	rt.RetCode = int64(errorcode.ErrorCode_Success)
	errCh := make(chan error, 2)
	done := make(chan struct{})
	var bridgeWG sync.WaitGroup

	bridgeWG.Add(3)
	go func() {
		defer bridgeWG.Done()
		bridgeWebsocketToTerminal(streamCtx, conn, terminalStream, requestID, sessionID, sandboxID, containerID, errCh)
	}()
	go func() {
		defer bridgeWG.Done()
		bridgeTerminalToWebsocket(streamCtx, terminalWebsocketConnWriter{conn: conn, writeMu: writeMu}, terminalStream, sessionID, errCh, done)
	}()
	go func() {
		defer bridgeWG.Done()
		<-streamCtx.Done()
		_ = conn.SetReadDeadline(time.Now())
	}()

	select {
	case <-done:
	case err := <-errCh:
		if err != nil {
			closeReason = err.Error()
			log.G(ctx).Warnf("terminal bridge closed: %v", err)
		} else {
			closeReason = "client_closed"
		}
		waitTerminalBridgeDone(ctx, done, terminalCleanupWaitTimeout)
	case <-ctx.Done():
		closeReason = ctx.Err().Error()
	}
	cancel()
	waitTerminalBridgeGoroutines(ctx, &bridgeWG, terminalCleanupWaitTimeout)
	drainTerminalBridgeErrors(ctx, errCh)
}

func waitTerminalBridgeDone(ctx context.Context, done <-chan struct{}, timeout time.Duration) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-ctx.Done():
	case <-timer.C:
		log.G(ctx).Warnf("terminal cleanup wait timeout reached")
	}
}

func waitTerminalBridgeGoroutines(ctx context.Context, wg *sync.WaitGroup, timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	waitTerminalBridgeDone(ctx, done, timeout)
}

func resolveTerminalTarget(ctx context.Context, requestID, sandboxID, containerID, instanceType string) (*types.SandboxData, *types.ContainerInfo, string, error) {
	info := sandbox.SandboxInfo(ctx, &types.GetCubeSandboxReq{
		RequestID:    requestID,
		SandboxID:    sandboxID,
		InstanceType: instanceType,
	})
	if info == nil || info.Ret == nil {
		return nil, nil, "", fmt.Errorf("sandbox lookup failed")
	}
	if info.Ret.RetCode != int(errorcode.ErrorCode_Success) {
		return nil, nil, "", fmt.Errorf("%s", info.Ret.RetMsg)
	}
	if len(info.Data) == 0 {
		return nil, nil, "", fmt.Errorf("sandbox not found")
	}
	target := info.Data[0]
	if target.Status != terminalContainerRunning {
		return nil, nil, "", fmt.Errorf("sandbox is not running")
	}

	selected := selectTerminalContainer(sandboxID, containerID, target.Containers)
	if selected == nil {
		if containerID == "" {
			return nil, nil, "", fmt.Errorf("no running container found")
		}
		return nil, nil, "", fmt.Errorf("container %s not found", containerID)
	}
	if selected.Status != terminalContainerRunning {
		return nil, nil, "", fmt.Errorf("container %s is not running", selected.ContainerID)
	}

	hostIP := strings.TrimSpace(target.HostIP)
	if hostIP == "" {
		if cache := localcache.GetSandboxCache(sandboxID); cache != nil {
			hostIP = cache.HostIP
		}
	}
	if hostIP == "" {
		if proxyMap, ok := localcache.GetSandboxProxyMap(ctx, sandboxID); ok {
			hostIP = proxyMap.HostIP
		}
	}
	if hostIP == "" {
		return nil, nil, "", fmt.Errorf("sandbox host ip is empty")
	}
	return target, selected, hostIP, nil
}

func selectTerminalContainer(sandboxID, containerID string, containers []*types.ContainerInfo) *types.ContainerInfo {
	for _, c := range containers {
		if containerID != "" && c.ContainerID == containerID {
			return c
		}
		if containerID == "" && c.Status == terminalContainerRunning && (c.Type == "sandbox" || c.ContainerID == sandboxID) {
			return c
		}
	}
	if containerID == "" {
		for _, c := range containers {
			if c.Status == terminalContainerRunning {
				return c
			}
		}
	}
	return nil
}

func bridgeWebsocketToTerminal(ctx context.Context, conn *websocket.Conn, stream *cubelet.TerminalStream, requestID, sessionID, sandboxID, containerID string, errCh chan<- error) {
	for {
		select {
		case <-ctx.Done():
			errCh <- ctx.Err()
			return
		default:
		}
		_ = conn.SetReadDeadline(time.Now().Add(terminalWebsocketReadTimeout))
		messageType, data, err := conn.ReadMessage()
		if err != nil {
			_ = stream.Send(&cubebox.TerminalFrame{Type: cubebox.TerminalFrame_CLOSE, RequestID: requestID, SessionId: sessionID, SandboxId: sandboxID, ContainerId: containerID})
			errCh <- err
			return
		}
		switch messageType {
		case websocket.BinaryMessage:
			if err := stream.Send(&cubebox.TerminalFrame{
				Type:        cubebox.TerminalFrame_INPUT,
				RequestID:   requestID,
				SessionId:   sessionID,
				SandboxId:   sandboxID,
				ContainerId: containerID,
				Data:        data,
			}); err != nil {
				errCh <- err
				return
			}
		case websocket.TextMessage:
			var frame terminalWSControlFrame
			if err := json.Unmarshal(data, &frame); err != nil {
				continue
			}
			var sendErr error
			switch strings.ToLower(frame.Type) {
			case "resize":
				if frame.Rows > 0 && frame.Cols > 0 {
					sendErr = stream.Send(&cubebox.TerminalFrame{
						Type:        cubebox.TerminalFrame_RESIZE,
						RequestID:   requestID,
						SessionId:   sessionID,
						SandboxId:   sandboxID,
						ContainerId: containerID,
						Rows:        frame.Rows,
						Cols:        frame.Cols,
					})
				}
			case "ping":
				sendErr = stream.Send(&cubebox.TerminalFrame{Type: cubebox.TerminalFrame_PING, RequestID: requestID, SessionId: sessionID, SandboxId: sandboxID, ContainerId: containerID})
			case "close":
				sendErr = stream.Send(&cubebox.TerminalFrame{Type: cubebox.TerminalFrame_CLOSE, RequestID: requestID, SessionId: sessionID, SandboxId: sandboxID, ContainerId: containerID})
				errCh <- sendErr
				return
			}
			if sendErr != nil {
				errCh <- sendErr
				return
			}
		case websocket.CloseMessage:
			_ = stream.Send(&cubebox.TerminalFrame{Type: cubebox.TerminalFrame_CLOSE, RequestID: requestID, SessionId: sessionID, SandboxId: sandboxID, ContainerId: containerID})
			errCh <- nil
			return
		}
	}
}

type terminalWebsocketWriter interface {
	writeControl(terminalWSControlFrame) error
	writeMessage(messageType int, data []byte) error
}

type terminalWebsocketConnWriter struct {
	conn    *websocket.Conn
	writeMu *sync.Mutex
}

func (w terminalWebsocketConnWriter) writeControl(frame terminalWSControlFrame) error {
	return writeTerminalControl(w.conn, w.writeMu, frame)
}

func (w terminalWebsocketConnWriter) writeMessage(messageType int, data []byte) error {
	return writeTerminalMessage(w.conn, w.writeMu, messageType, data)
}

func bridgeTerminalToWebsocket(ctx context.Context, writer terminalWebsocketWriter, stream *cubelet.TerminalStream, sessionID string, errCh chan<- error, done chan<- struct{}) {
	defer close(done)
	for {
		frame, err := stream.Recv()
		if err != nil {
			if !terminalStreamRecvClean(ctx, err) {
				_ = writer.writeControl(terminalWSControlFrame{Type: "error", Message: terminalConnectionLostMessage, SessionID: sessionID})
			}
			errCh <- err
			return
		}
		switch frame.GetType() {
		case cubebox.TerminalFrame_OUTPUT:
			err = writer.writeMessage(websocket.BinaryMessage, frame.GetData())
		case cubebox.TerminalFrame_STATUS:
			err = writer.writeControl(terminalWSControlFrame{Type: "status", Message: frame.GetMessage(), SessionID: sessionID})
		case cubebox.TerminalFrame_ERROR:
			err = writer.writeControl(terminalWSControlFrame{Type: "error", Message: frame.GetMessage(), SessionID: sessionID})
		case cubebox.TerminalFrame_EXIT:
			err = writer.writeControl(terminalWSControlFrame{Type: "exit", ExitCode: frame.GetExitCode(), SessionID: sessionID})
			_ = writer.writeMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "terminal exited"))
			return
		case cubebox.TerminalFrame_PONG:
			err = writer.writeControl(terminalWSControlFrame{Type: "pong", SessionID: sessionID})
		}
		if err != nil {
			errCh <- err
			return
		}
	}
}

func terminalStreamRecvClean(ctx context.Context, err error) bool {
	if err == nil || errors.Is(err, io.EOF) {
		return true
	}
	return ctx.Err() != nil
}

func drainTerminalBridgeErrors(ctx context.Context, errCh <-chan error) {
	for {
		select {
		case err := <-errCh:
			if err != nil {
				log.G(ctx).Warnf("terminal bridge secondary error: %v", err)
			}
		default:
			return
		}
	}
}

func writeTerminalControl(conn *websocket.Conn, writeMu *sync.Mutex, frame terminalWSControlFrame) error {
	data, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	return writeTerminalMessage(conn, writeMu, websocket.TextMessage, data)
}

func writeTerminalMessage(conn *websocket.Conn, writeMu *sync.Mutex, messageType int, data []byte) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	_ = conn.SetWriteDeadline(time.Now().Add(terminalWebsocketWriteTimeout))
	return conn.WriteMessage(messageType, data)
}

func parseTerminalUint32(raw string, fallback uint32) uint32 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseUint(raw, 10, 32)
	if err != nil || v == 0 {
		return fallback
	}
	return uint32(v)
}

func terminalAuditOperator(ctx context.Context, headerValue string) string {
	if operator := sanitizeTerminalAuditOperator(headerValue); operator != "" {
		return operator
	}
	return sanitizeTerminalAuditOperator(constants.GetUA(ctx))
}

func sanitizeTerminalAuditOperator(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
		if b.Len() >= 128 {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

func logTerminalAudit(ctx context.Context, event, requestID, sessionID, sandboxID, containerID, operator, remoteAddr, reason string) {
	log.G(ctx).WithFields(map[string]any{
		"event":        event,
		"RequestId":    requestID,
		"SessionId":    sessionID,
		"SandboxID":    sandboxID,
		"ContainerID":  containerID,
		"Operator":     operator,
		"RemoteAddr":   remoteAddr,
		"CloseReason":  reason,
		"audit_schema": "terminal.access.v1",
	}).Info(event)
}
