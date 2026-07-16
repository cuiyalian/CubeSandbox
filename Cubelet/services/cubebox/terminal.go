// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/cio"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	"github.com/google/uuid"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/Cubelet/api/services/cubebox/v1"
	errorcodev1 "github.com/tencentcloud/CubeSandbox/Cubelet/api/services/errorcode/v1"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/recov"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/cubelog"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

var terminalIdleTimeout = 15 * time.Minute
var terminalCloseGraceTimeout = 5 * time.Second
var terminalKillWaitTimeout = 5 * time.Second
var terminalDeleteRetryInterval = 100 * time.Millisecond
var terminalActiveSessions = newTerminalSessionLimiter(terminalMaxSessionsPerSandbox, terminalMaxSessionsGlobal)

const terminalMaxSessionsPerSandbox = 5
const terminalMaxSessionsGlobal = 100
const terminalSessionLimitMessage = "terminal session limit reached; close another terminal and retry"

var errTerminalSessionLimit = errors.New("terminal session limit reached")

type terminalSessionLimiter struct {
	mu            sync.Mutex
	perSandbox    map[string]int
	global        int
	maxPerSandbox int
	maxGlobal     int
}

func newTerminalSessionLimiter(maxPerSandbox, maxGlobal int) *terminalSessionLimiter {
	return &terminalSessionLimiter{
		perSandbox:    make(map[string]int),
		maxPerSandbox: maxPerSandbox,
		maxGlobal:     maxGlobal,
	}
}

func (l *terminalSessionLimiter) acquire(sandboxID string) (func(), error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.maxGlobal > 0 && l.global >= l.maxGlobal {
		return nil, errTerminalSessionLimit
	}
	if l.maxPerSandbox > 0 && l.perSandbox[sandboxID] >= l.maxPerSandbox {
		return nil, errTerminalSessionLimit
	}

	l.global++
	l.perSandbox[sandboxID]++
	var releaseOnce sync.Once
	return func() {
		releaseOnce.Do(func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			if l.global > 0 {
				l.global--
			}
			if l.perSandbox[sandboxID] <= 1 {
				delete(l.perSandbox, sandboxID)
				return
			}
			l.perSandbox[sandboxID]--
		})
	}, nil
}

type terminalStreamSender interface {
	Send(*cubeboxv1.TerminalFrame) error
}

type terminalOutputWriter struct {
	stream      terminalStreamSender
	sendMu      *sync.Mutex
	lastActive  *int64
	requestID   string
	sessionID   string
	sandboxID   string
	containerID string
}

func (w *terminalOutputWriter) Write(data []byte) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	cp := append([]byte(nil), data...)
	err := terminalSend(w.stream, w.sendMu, &cubeboxv1.TerminalFrame{
		Type:        cubeboxv1.TerminalFrame_OUTPUT,
		RequestID:   w.requestID,
		SessionId:   w.sessionID,
		SandboxId:   w.sandboxID,
		ContainerId: w.containerID,
		Data:        cp,
	})
	if err != nil {
		return 0, err
	}
	terminalMarkActive(w.lastActive)
	return len(data), nil
}

func terminalMarkActive(lastActive *int64) {
	atomic.StoreInt64(lastActive, time.Now().UnixNano())
}

func terminalIdleExpired(lastActive int64, now time.Time, timeout time.Duration) bool {
	return now.Sub(time.Unix(0, lastActive)) >= timeout
}

func terminalFrameRefreshesIdle(frame *cubeboxv1.TerminalFrame) bool {
	return frame.GetType() == cubeboxv1.TerminalFrame_INPUT && len(frame.GetData()) > 0
}

func terminalStreamClosedCleanly(err error) bool {
	return errors.Is(err, io.EOF) || grpcstatus.Code(err) == codes.Canceled || grpcstatus.Code(err) == codes.OK
}

func terminalSend(stream terminalStreamSender, sendMu *sync.Mutex, frame *cubeboxv1.TerminalFrame) error {
	if sendMu != nil {
		sendMu.Lock()
		defer sendMu.Unlock()
	}
	return stream.Send(frame)
}

func terminalTrySendErr(errCh chan<- error, err error) {
	select {
	case errCh <- err:
	default:
	}
}

type terminalProcessKiller interface {
	Kill(context.Context, syscall.Signal, ...containerd.KillOpts) error
}

type terminalProcessDeleter interface {
	Delete(context.Context, ...containerd.ProcessDeleteOpts) (*containerd.ExitStatus, error)
}

func terminalKillProcess(ctx context.Context, process terminalProcessKiller) error {
	return process.Kill(ctx, syscall.SIGKILL)
}

func terminalDeleteRetryable(err error) bool {
	return errdefs.IsFailedPrecondition(err) ||
		strings.Contains(err.Error(), "process must be stopped") ||
		strings.Contains(err.Error(), "current process state")
}

func terminalDeleteProcess(ctx context.Context, process terminalProcessDeleter, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		_, err := process.Delete(ctx)
		if err == nil || errdefs.IsNotFound(err) {
			return nil
		}
		if !terminalDeleteRetryable(err) || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(terminalDeleteRetryInterval):
		}
	}
}

func terminalWaitDone(done <-chan struct{}, timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

func terminalRecover(ctx context.Context, errCh chan<- error, scope string) func(interface{}) {
	return func(panicError interface{}) {
		log.G(ctx).Fatalf("Terminal %s panic info:%s, stack:%s", scope, panicError, string(debug.Stack()))
		terminalTrySendErr(errCh, fmt.Errorf("terminal %s panic: %v", scope, panicError))
	}
}

func (s *service) Terminal(stream cubeboxv1.CubeboxMgr_TerminalServer) (err error) {
	var rspCode errorcodev1.ErrorCode = errorcodev1.ErrorCode_Success
	var requestID, sessionID, sandboxID, containerID string
	startTime := time.Now()
	defer func() {
		workflowErr := err
		if rspCode != errorcodev1.ErrorCode_Success && workflowErr == nil {
			workflowErr = fmt.Errorf("terminal stream failed: %s", rspCode.String())
		}
		workflow.RecordCreateMetricIfGreaterThan(stream.Context(), workflowErr, constants.CubeExecProcessId, time.Since(startTime), 50*time.Millisecond)
	}()
	defer recov.HandleCrash(func(panicError interface{}) {
		log.G(stream.Context()).Fatalf("Terminal panic info:%s, stack:%s", panicError, string(debug.Stack()))
		err = fmt.Errorf("terminal panic: %v", panicError)
	})

	initFrame, err := stream.Recv()
	if err != nil {
		return err
	}
	if initFrame.GetType() != cubeboxv1.TerminalFrame_INIT {
		return fmt.Errorf("first terminal frame must be INIT")
	}

	requestID = initFrame.GetRequestID()
	sessionID = initFrame.GetSessionId()
	if sessionID == "" {
		sessionID = uuid.NewString()
	}
	sandboxID = initFrame.GetSandboxId()
	containerID = initFrame.GetContainerId()

	ctx := namespaces.WithNamespace(stream.Context(), namespaces.Default)
	rt := &CubeLog.RequestTrace{
		Action:       "Terminal",
		RequestID:    requestID,
		InstanceID:   sandboxID,
		ContainerID:  containerID,
		Caller:       constants.CubeboxServiceID.ID(),
		Callee:       s.engine.ID(),
		CalleeAction: "Terminal",
	}
	ctx = CubeLog.WithRequestTrace(ctx, rt)
	log.G(ctx).Infof("Terminal:%s", utils.InterfaceToString(initFrame))

	if sandboxID == "" || containerID == "" {
		rspCode = errorcodev1.ErrorCode_InvalidParamFormat
		_ = terminalSend(stream, nil, terminalErrorFrame(requestID, sessionID, sandboxID, containerID, "sandbox_id and container_id are required"))
		return nil
	}

	sb, err := s.cubeboxMgr.cubeboxManger.Get(ctx, sandboxID)
	if err != nil {
		rspCode = errorcodev1.ErrorCode_InvalidParamFormat
		log.G(ctx).Warnf("terminal get sandbox failed: %v", err)
		_ = terminalSend(stream, nil, terminalErrorFrame(requestID, sessionID, sandboxID, containerID, "sandbox not found"))
		return nil
	}
	processNamespace := namespaces.Default
	if sb.Namespace != "" {
		processNamespace = sb.Namespace
		ctx = namespaces.WithNamespace(ctx, sb.Namespace)
	}

	container, err := sb.Get(containerID)
	if err != nil {
		rspCode = errorcodev1.ErrorCode_InvalidParamFormat
		log.G(ctx).Warnf("terminal get container failed: %v", err)
		_ = terminalSend(stream, nil, terminalErrorFrame(requestID, sessionID, sandboxID, containerID, "container not found"))
		return nil
	}

	task, err := container.Container.Task(ctx, nil)
	if err != nil {
		rspCode = errorcodev1.ErrorCode_InvalidParamFormat
		log.G(ctx).Warnf("terminal get task failed: %v", err)
		_ = terminalSend(stream, nil, terminalErrorFrame(requestID, sessionID, sandboxID, containerID, "container task is not available"))
		return nil
	}

	execReq := &cubeboxv1.ExecCubeSandboxRequest{
		RequestID:   requestID,
		SandboxId:   sandboxID,
		ContainerId: containerID,
		Terminal:    true,
		Args:        []string{"/bin/sh"},
	}
	pspec, err := generateExecProcessSpec(ctx, task, execReq)
	if err != nil {
		rspCode = errorcodev1.ErrorCode_InvalidParamFormat
		log.G(ctx).Warnf("terminal process spec failed: %v", err)
		_ = terminalSend(stream, nil, terminalErrorFrame(requestID, sessionID, sandboxID, containerID, "failed to prepare terminal process"))
		return nil
	}

	sendMu := &sync.Mutex{}
	var lastActive int64
	terminalMarkActive(&lastActive)
	stdinReader, stdinWriter := io.Pipe()
	var closeStdinOnce sync.Once
	closeStdin := func(closeErr error) {
		closeStdinOnce.Do(func() {
			_ = stdinWriter.CloseWithError(closeErr)
		})
	}
	outputWriter := &terminalOutputWriter{
		stream:      stream,
		sendMu:      sendMu,
		lastActive:  &lastActive,
		requestID:   requestID,
		sessionID:   sessionID,
		sandboxID:   sandboxID,
		containerID: containerID,
	}
	ioCreator := cio.NewCreator(
		cio.WithStreams(stdinReader, outputWriter, nil),
		cio.WithTerminal,
		cio.WithFIFODir("/data/cubelet/fifo"),
	)

	releaseTerminalSession, limitErr := terminalActiveSessions.acquire(sandboxID)
	if limitErr != nil {
		rspCode = errorcodev1.ErrorCode_ConcurrentLimited
		closeStdin(limitErr)
		log.G(ctx).Warnf("terminal session limit reached for sandbox %s", sandboxID)
		_ = terminalSend(stream, sendMu, terminalErrorFrame(requestID, sessionID, sandboxID, containerID, terminalSessionLimitMessage))
		return nil
	}
	defer releaseTerminalSession()

	execID := fmt.Sprintf("cubelet-terminal-%s", uuid.NewString())
	process, err := task.Exec(ctx, execID, pspec, ioCreator)
	if err != nil {
		rspCode = errorcodev1.ErrorCode_ExecCommandInSandboxFailed
		closeStdin(err)
		log.G(ctx).Warnf("terminal exec failed: %v", err)
		_ = terminalSend(stream, sendMu, terminalErrorFrame(requestID, sessionID, sandboxID, containerID, "failed to start terminal shell"))
		return nil
	}
	// containerd does not document Process method concurrency guarantees here;
	// all terminal process calls below go through these closures.
	processMu := &sync.Mutex{}
	processIO := process.IO()
	cleanupCtx := func() context.Context {
		return namespaces.WithNamespace(context.Background(), processNamespace)
	}
	closeProcessIO := func() error {
		processMu.Lock()
		defer processMu.Unlock()
		return process.CloseIO(cleanupCtx(), containerd.WithStdinCloser)
	}
	deleteProcess := func() error {
		processMu.Lock()
		defer processMu.Unlock()
		return terminalDeleteProcess(cleanupCtx(), process, terminalKillWaitTimeout)
	}
	killProcess := func() error {
		processMu.Lock()
		defer processMu.Unlock()
		return terminalKillProcess(cleanupCtx(), process)
	}
	resizeProcess := func(cols, rows uint32) error {
		processMu.Lock()
		defer processMu.Unlock()
		return process.Resize(ctx, cols, rows)
	}
	var waitIOOnce sync.Once
	waitIO := func() {
		waitIOOnce.Do(func() {
			if processIO != nil {
				processIO.Wait()
			}
		})
	}
	done := make(chan struct{})
	watcherStarted := false
	defer func() {
		closeStdin(io.EOF)
		if closeErr := closeProcessIO(); closeErr != nil {
			log.G(ctx).Warnf("terminal close process IO failed: %v", closeErr)
		}
		waitIO()
		if watcherStarted {
			select {
			case <-done:
			default:
				if killErr := killProcess(); killErr != nil {
					log.G(ctx).Warnf("terminal kill during cleanup failed: %v", killErr)
				}
				_ = terminalWaitDone(done, terminalKillWaitTimeout)
			}
		} else {
			if killErr := killProcess(); killErr != nil {
				log.G(ctx).Warnf("terminal kill before watcher start failed: %v", killErr)
			}
		}
		if deleteErr := deleteProcess(); deleteErr != nil {
			log.G(ctx).Warnf("terminal delete exec process failed: %v", deleteErr)
		}
	}()

	statusC, err := process.Wait(ctx)
	if err != nil {
		rspCode = errorcodev1.ErrorCode_ExecCommandInSandboxFailed
		log.G(ctx).Warnf("terminal wait setup failed: %v", err)
		_ = terminalSend(stream, sendMu, terminalErrorFrame(requestID, sessionID, sandboxID, containerID, "failed to monitor terminal shell"))
		return nil
	}

	if err := process.Start(ctx); err != nil {
		rspCode = errorcodev1.ErrorCode_ExecCommandInSandboxFailed
		log.G(ctx).Warnf("terminal start failed: %v", err)
		_ = terminalSend(stream, sendMu, terminalErrorFrame(requestID, sessionID, sandboxID, containerID, "failed to start terminal shell"))
		return nil
	}

	if initFrame.GetRows() > 0 && initFrame.GetCols() > 0 {
		_ = resizeProcess(initFrame.GetCols(), initFrame.GetRows())
	}
	if err := terminalSend(stream, sendMu, &cubeboxv1.TerminalFrame{
		Type:        cubeboxv1.TerminalFrame_STATUS,
		RequestID:   requestID,
		SessionId:   sessionID,
		SandboxId:   sandboxID,
		ContainerId: containerID,
		Message:     "connected",
	}); err != nil {
		rspCode = errorcodev1.ErrorCode_ExecCommandInSandboxFailed
		return err
	}

	closeRequested := make(chan struct{})
	var closeRequestedOnce sync.Once
	markCloseRequested := func() {
		closeRequestedOnce.Do(func() {
			close(closeRequested)
		})
	}
	errCh := make(chan error, 2)
	watcherStarted = true
	recov.GoWithRecover(func() {
		defer close(done)
		var status containerd.ExitStatus
		select {
		case statusResult, ok := <-statusC:
			if !ok {
				return
			}
			status = statusResult
		case <-ctx.Done():
			select {
			case statusResult, ok := <-statusC:
				if !ok {
					return
				}
				status = statusResult
			case <-time.After(terminalCloseGraceTimeout):
				return
			}
		}
		code, _, waitErr := status.Result()
		if waitErr != nil {
			errCh <- waitErr
			return
		}
		closeStdin(io.EOF)
		_ = closeProcessIO()
		waitIO()
		_ = terminalSend(stream, sendMu, &cubeboxv1.TerminalFrame{
			Type:        cubeboxv1.TerminalFrame_EXIT,
			RequestID:   requestID,
			SessionId:   sessionID,
			SandboxId:   sandboxID,
			ContainerId: containerID,
			ExitCode:    int32(code),
		})
	}, terminalRecover(ctx, errCh, "process watcher"))

	recov.GoWithRecover(func() {
		for {
			frame, recvErr := stream.Recv()
			if recvErr != nil {
				closeStdin(recvErr)
				_ = closeProcessIO()
				if terminalStreamClosedCleanly(recvErr) {
					log.G(ctx).Debugf("terminal stream closed cleanly: %v", recvErr)
				} else {
					errCh <- recvErr
				}
				markCloseRequested()
				return
			}
			switch frame.GetType() {
			case cubeboxv1.TerminalFrame_INPUT:
				if len(frame.GetData()) > 0 {
					if terminalFrameRefreshesIdle(frame) {
						terminalMarkActive(&lastActive)
					}
					if _, writeErr := stdinWriter.Write(frame.GetData()); writeErr != nil {
						errCh <- writeErr
						return
					}
				}
			case cubeboxv1.TerminalFrame_RESIZE:
				if frame.GetRows() > 0 && frame.GetCols() > 0 {
					if resizeErr := resizeProcess(frame.GetCols(), frame.GetRows()); resizeErr != nil {
						errCh <- resizeErr
						return
					}
				}
			case cubeboxv1.TerminalFrame_PING:
				if sendErr := terminalSend(stream, sendMu, &cubeboxv1.TerminalFrame{
					Type:        cubeboxv1.TerminalFrame_PONG,
					RequestID:   requestID,
					SessionId:   sessionID,
					SandboxId:   sandboxID,
					ContainerId: containerID,
				}); sendErr != nil {
					errCh <- sendErr
					return
				}
			case cubeboxv1.TerminalFrame_CLOSE:
				closeStdin(io.EOF)
				_ = closeProcessIO()
				markCloseRequested()
				return
			}
		}
	}, terminalRecover(ctx, errCh, "stream receiver"))

	idleTicker := time.NewTicker(30 * time.Second)
	defer idleTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			rspCode = errorcodev1.ErrorCode_ExecCommandInSandboxFailed
			log.G(ctx).Debugf("terminal context closed: %v", ctx.Err())
			return nil
		case <-done:
			return nil
		case <-closeRequested:
			select {
			case <-done:
				return nil
			default:
				if killErr := killProcess(); killErr != nil {
					log.G(ctx).Warnf("terminal kill after close request failed: %v", killErr)
				} else if !terminalWaitDone(done, terminalKillWaitTimeout) {
					log.G(ctx).Warnf("terminal exec did not exit after kill")
				}
				return nil
			}
		case terminalErr := <-errCh:
			if terminalErr != nil {
				rspCode = errorcodev1.ErrorCode_ExecCommandInSandboxFailed
				log.G(ctx).Warnf("terminal session failed: %v", terminalErr)
				_ = terminalSend(stream, sendMu, terminalErrorFrame(requestID, sessionID, sandboxID, containerID, "terminal session failed"))
				return nil
			}
		case <-idleTicker.C:
			if terminalIdleExpired(atomic.LoadInt64(&lastActive), time.Now(), terminalIdleTimeout) {
				rspCode = errorcodev1.ErrorCode_ExecCommandInSandboxFailed
				_ = terminalSend(stream, sendMu, terminalErrorFrame(requestID, sessionID, sandboxID, containerID, "terminal idle timeout"))
				return nil
			}
		}
	}
}

func terminalErrorFrame(requestID, sessionID, sandboxID, containerID, message string) *cubeboxv1.TerminalFrame {
	return &cubeboxv1.TerminalFrame{
		Type:        cubeboxv1.TerminalFrame_ERROR,
		RequestID:   requestID,
		SessionId:   sessionID,
		SandboxId:   sandboxID,
		ContainerId: containerID,
		Message:     message,
	}
}
