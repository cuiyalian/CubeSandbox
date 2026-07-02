// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"errors"
	"fmt"
	"io"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/cio"
	"github.com/containerd/containerd/v2/pkg/namespaces"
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
	terminalMarkActive(w.lastActive)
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
	return len(data), nil
}

func terminalMarkActive(lastActive *int64) {
	atomic.StoreInt64(lastActive, time.Now().UnixNano())
}

func terminalIdleExpired(lastActive int64, now time.Time, timeout time.Duration) bool {
	return now.Sub(time.Unix(0, lastActive)) > timeout
}

func terminalFrameRefreshesIdle(frame *cubeboxv1.TerminalFrame) bool {
	return frame.GetType() == cubeboxv1.TerminalFrame_INPUT && len(frame.GetData()) > 0
}

func terminalStreamClosedCleanly(err error) bool {
	return errors.Is(err, io.EOF) || grpcstatus.Code(err) == codes.Canceled || grpcstatus.Code(err) == codes.OK
}

func terminalSend(stream terminalStreamSender, sendMu *sync.Mutex, frame *cubeboxv1.TerminalFrame) error {
	sendMu.Lock()
	defer sendMu.Unlock()
	return stream.Send(frame)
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
		_ = terminalSend(stream, &sync.Mutex{}, terminalErrorFrame(requestID, sessionID, sandboxID, containerID, "sandbox_id and container_id are required"))
		return nil
	}

	sb, err := s.cubeboxMgr.cubeboxManger.Get(ctx, sandboxID)
	if err != nil {
		rspCode = errorcodev1.ErrorCode_InvalidParamFormat
		_ = terminalSend(stream, &sync.Mutex{}, terminalErrorFrame(requestID, sessionID, sandboxID, containerID, fmt.Sprintf("failed to get sandbox: %v", err)))
		return nil
	}
	if sb.Namespace != "" {
		ctx = namespaces.WithNamespace(ctx, sb.Namespace)
	}

	container, err := sb.Get(containerID)
	if err != nil {
		rspCode = errorcodev1.ErrorCode_InvalidParamFormat
		_ = terminalSend(stream, &sync.Mutex{}, terminalErrorFrame(requestID, sessionID, sandboxID, containerID, fmt.Sprintf("container with id %s not found: %v", containerID, err)))
		return nil
	}

	task, err := container.Container.Task(ctx, nil)
	if err != nil {
		rspCode = errorcodev1.ErrorCode_InvalidParamFormat
		_ = terminalSend(stream, &sync.Mutex{}, terminalErrorFrame(requestID, sessionID, sandboxID, containerID, fmt.Sprintf("failed to get task for container: %v", err)))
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
		_ = terminalSend(stream, &sync.Mutex{}, terminalErrorFrame(requestID, sessionID, sandboxID, containerID, fmt.Sprintf("failed to generate terminal process spec: %v", err)))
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

	execID := fmt.Sprintf("cubelet-terminal-%s", uuid.NewString())
	process, err := task.Exec(ctx, execID, pspec, ioCreator)
	if err != nil {
		rspCode = errorcodev1.ErrorCode_ExecCommandInSandboxFailed
		closeStdin(err)
		_ = terminalSend(stream, sendMu, terminalErrorFrame(requestID, sessionID, sandboxID, containerID, fmt.Sprintf("failed to exec terminal process: %v", err)))
		return nil
	}
	var waitIOOnce sync.Once
	waitIO := func() {
		waitIOOnce.Do(func() {
			if process.IO() != nil {
				process.IO().Wait()
			}
		})
	}
	defer func() {
		closeStdin(io.EOF)
		_ = process.CloseIO(ctx, containerd.WithStdinCloser)
		_, _ = process.Delete(ctx)
		waitIO()
	}()

	statusC, err := process.Wait(ctx)
	if err != nil {
		rspCode = errorcodev1.ErrorCode_ExecCommandInSandboxFailed
		_ = terminalSend(stream, sendMu, terminalErrorFrame(requestID, sessionID, sandboxID, containerID, fmt.Sprintf("failed to wait terminal process: %v", err)))
		return nil
	}

	if err := process.Start(ctx); err != nil {
		rspCode = errorcodev1.ErrorCode_ExecCommandInSandboxFailed
		_ = terminalSend(stream, sendMu, terminalErrorFrame(requestID, sessionID, sandboxID, containerID, fmt.Sprintf("failed to start terminal process: %v", err)))
		return nil
	}

	if initFrame.GetRows() > 0 && initFrame.GetCols() > 0 {
		_ = process.Resize(ctx, initFrame.GetCols(), initFrame.GetRows())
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

	done := make(chan struct{})
	errCh := make(chan error, 2)
	go func() {
		defer close(done)
		status, ok := <-statusC
		if !ok {
			return
		}
		code, _, waitErr := status.Result()
		if waitErr != nil {
			errCh <- waitErr
			return
		}
		closeStdin(io.EOF)
		_ = process.CloseIO(ctx, containerd.WithStdinCloser)
		waitIO()
		_ = terminalSend(stream, sendMu, &cubeboxv1.TerminalFrame{
			Type:        cubeboxv1.TerminalFrame_EXIT,
			RequestID:   requestID,
			SessionId:   sessionID,
			SandboxId:   sandboxID,
			ContainerId: containerID,
			ExitCode:    int32(code),
		})
	}()

	go func() {
		for {
			frame, recvErr := stream.Recv()
			if recvErr != nil {
				closeStdin(recvErr)
				_ = process.CloseIO(ctx, containerd.WithStdinCloser)
				if !terminalStreamClosedCleanly(recvErr) {
					errCh <- recvErr
				}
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
					if resizeErr := process.Resize(ctx, frame.GetCols(), frame.GetRows()); resizeErr != nil {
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
				_ = process.CloseIO(ctx, containerd.WithStdinCloser)
				return
			}
		}
	}()

	idleTicker := time.NewTicker(30 * time.Second)
	defer idleTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			rspCode = errorcodev1.ErrorCode_ExecCommandInSandboxFailed
			return nil
		case <-done:
			return nil
		case terminalErr := <-errCh:
			if terminalErr != nil {
				rspCode = errorcodev1.ErrorCode_ExecCommandInSandboxFailed
				_ = terminalSend(stream, sendMu, terminalErrorFrame(requestID, sessionID, sandboxID, containerID, terminalErr.Error()))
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
