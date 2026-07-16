// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 Tencent. All rights reserved.

import { useCallback, useEffect, useMemo, useRef, useState, type PointerEvent as ReactPointerEvent } from 'react';
import * as Dialog from '@radix-ui/react-dialog';
import { FitAddon } from '@xterm/addon-fit';
import { WebLinksAddon } from '@xterm/addon-web-links';
import { Terminal } from '@xterm/xterm';
import '@xterm/xterm/css/xterm.css';
import { Copy, Maximize2, Minimize2, Minus, Plus, RefreshCw, X } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { sandboxApi, type SandboxContainer } from '@/api/client';
import { Button } from '@/components/ui/button';
import { cn } from '@/lib/utils';

type TerminalStatus = 'idle' | 'connecting' | 'reconnecting' | 'connected' | 'closed' | 'error';

interface TerminalWindowRect {
  width: number;
  height: number;
  left: number;
  top: number;
}

interface TerminalDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onSessionActiveChange?: (active: boolean) => void;
  sandboxID: string;
  containers?: SandboxContainer[];
}

interface TerminalControlFrame {
  type?: string;
  message?: string;
  exitCode?: number;
}

interface TerminalSessionState {
  id: string;
  sequence: number;
  containerID: string;
  status: TerminalStatus;
  message: string;
  reconnectAttempt: number;
  reconnectToken: number;
  copyToken: number;
}

interface TerminalSessionPaneProps {
  session: TerminalSessionState;
  active: boolean;
  sandboxID: string;
  fontSize: number;
  layoutVersion: string;
  onStatusChange: (
    id: string,
    status: TerminalStatus,
    message: string,
    reconnectAttempt: number
  ) => void;
  t: (key: string, options?: Record<string, unknown>) => string;
}

const encoder = new TextEncoder();
const terminalWindowMargin = 8;
const terminalWindowMinWidth = 560;
const terminalWindowMinHeight = 360;
const terminalWindowDefaultWidth = 1080;
const terminalWindowDefaultHeight = 720;
const terminalMaxReconnectAttempts = 5;
const terminalReconnectBaseDelayMs = 1000;
const terminalReconnectMaxDelayMs = 15_000;
const terminalMaxSessionsPerSandbox = 5;
const terminalCleanCloseCodes = new Set([1000, 1001]);

export function TerminalDialog({
  open,
  onOpenChange,
  onSessionActiveChange,
  sandboxID,
  containers = [],
}: TerminalDialogProps) {
  const { t } = useTranslation('sandboxDetail');
  const tr = (key: string, options?: Record<string, unknown>) => t(key as any, options as any);
  const terminalSessionSequenceRef = useRef(0);
  const initialSessionCreatedRef = useRef(false);
  const [sessions, setSessions] = useState<TerminalSessionState[]>([]);
  const [activeSessionId, setActiveSessionId] = useState('');
  const [fontSize, setFontSize] = useState(13);
  const [fullscreen, setFullscreen] = useState(false);
  const [windowRect, setWindowRect] = useState<TerminalWindowRect>(() => defaultTerminalWindowRect());

  const runningContainers = useMemo(
    () => containers.filter((container) => container.state === 'running'),
    [containers]
  );
  const defaultContainerID = useMemo(() => {
    return (
      runningContainers.find(
        (container) => container.type === 'sandbox' || container.containerID === sandboxID
      )?.containerID ?? runningContainers[0]?.containerID ?? ''
    );
  }, [runningContainers, sandboxID]);
  const [selectedContainerID, setSelectedContainerID] = useState('');

  const containerName = useCallback(
    (containerID: string) => {
      return (
        runningContainers.find((container) => container.containerID === containerID)?.name ||
        containerID ||
        sandboxID
      );
    },
    [runningContainers, sandboxID]
  );

  const addSession = useCallback(
    (containerID?: string) => {
      const resolvedContainerID = containerID || selectedContainerID || defaultContainerID;
      if (!resolvedContainerID || sessions.length >= terminalMaxSessionsPerSandbox) return;

      const sequence = terminalSessionSequenceRef.current + 1;
      terminalSessionSequenceRef.current = sequence;
      const session: TerminalSessionState = {
        id: `terminal-session-${sequence}`,
        sequence,
        containerID: resolvedContainerID,
        status: 'idle',
        message: '',
        reconnectAttempt: 0,
        reconnectToken: 0,
        copyToken: 0,
      };

      setSessions((current) => {
        if (current.length >= terminalMaxSessionsPerSandbox) return current;
        return [...current, session];
      });
      setActiveSessionId(session.id);
    },
    [defaultContainerID, selectedContainerID, sessions.length]
  );

  useEffect(() => {
    if (!open) {
      initialSessionCreatedRef.current = false;
      setSessions([]);
      setActiveSessionId('');
      onSessionActiveChange?.(false);
      return;
    }
    if (!initialSessionCreatedRef.current && sessions.length === 0 && defaultContainerID) {
      initialSessionCreatedRef.current = true;
      addSession(defaultContainerID);
    }
  }, [addSession, defaultContainerID, onSessionActiveChange, open, sessions.length]);

  useEffect(() => {
    if (!open) return;
    setSelectedContainerID((current) => {
      if (current && runningContainers.some((container) => container.containerID === current)) {
        return current;
      }
      return defaultContainerID;
    });
  }, [defaultContainerID, open, runningContainers]);

  useEffect(() => {
    if (sessions.length === 0) return;
    if (!sessions.some((session) => session.id === activeSessionId)) {
      setActiveSessionId(sessions[0].id);
    }
  }, [activeSessionId, sessions]);

  const hasActiveSession = useMemo(() => sessions.some((session) => terminalSessionIsActive(session.status)), [sessions]);
  useEffect(() => {
    onSessionActiveChange?.(hasActiveSession);
  }, [hasActiveSession, onSessionActiveChange]);

  const updateSessionStatus = useCallback(
    (id: string, status: TerminalStatus, message: string, reconnectAttempt: number) => {
      setSessions((current) =>
        current.map((session) =>
          session.id === id ? { ...session, status, message, reconnectAttempt } : session
        )
      );
    },
    []
  );

  const closeSession = (id: string) => {
    const index = sessions.findIndex((session) => session.id === id);
    const nextSessions = sessions.filter((session) => session.id !== id);
    setSessions(nextSessions);
    if (activeSessionId === id) {
      setActiveSessionId(nextSessions[Math.min(index, nextSessions.length - 1)]?.id ?? '');
    }
  };

  const requestActiveSessionReconnect = () => {
    if (!activeSessionId) return;
    setSessions((current) =>
      current.map((session) =>
        session.id === activeSessionId
          ? { ...session, reconnectToken: session.reconnectToken + 1 }
          : session
      )
    );
  };

  const requestActiveSessionCopy = () => {
    if (!activeSessionId) return;
    setSessions((current) =>
      current.map((session) =>
        session.id === activeSessionId ? { ...session, copyToken: session.copyToken + 1 } : session
      )
    );
  };

  useEffect(() => {
    if (!open || fullscreen) return;
    const handleWindowResize = () => {
      setWindowRect((rect) => clampTerminalWindowRect(rect));
    };
    window.addEventListener('resize', handleWindowResize);
    return () => window.removeEventListener('resize', handleWindowResize);
  }, [fullscreen, open]);

  const startWindowDrag = (event: ReactPointerEvent<HTMLDivElement>) => {
    if (fullscreen || isInteractiveDragTarget(event.target)) return;
    event.preventDefault();
    const startX = event.clientX;
    const startY = event.clientY;
    const startRect = windowRect;
    const onPointerMove = (moveEvent: PointerEvent) => {
      setWindowRect(
        clampTerminalWindowRect({
          ...startRect,
          left: startRect.left + moveEvent.clientX - startX,
          top: startRect.top + moveEvent.clientY - startY,
        })
      );
    };
    const onPointerUp = () => {
      document.removeEventListener('pointermove', onPointerMove);
      document.removeEventListener('pointerup', onPointerUp);
    };
    document.addEventListener('pointermove', onPointerMove);
    document.addEventListener('pointerup', onPointerUp, { once: true });
  };

  const startWindowResize = (event: ReactPointerEvent<HTMLButtonElement>) => {
    if (fullscreen) return;
    event.preventDefault();
    event.stopPropagation();
    const startX = event.clientX;
    const startY = event.clientY;
    const startRect = windowRect;
    const onPointerMove = (moveEvent: PointerEvent) => {
      setWindowRect(
        clampTerminalWindowRect({
          ...startRect,
          width: startRect.width + moveEvent.clientX - startX,
          height: startRect.height + moveEvent.clientY - startY,
        })
      );
    };
    const onPointerUp = () => {
      document.removeEventListener('pointermove', onPointerMove);
      document.removeEventListener('pointerup', onPointerUp);
    };
    document.addEventListener('pointermove', onPointerMove);
    document.addEventListener('pointerup', onPointerUp, { once: true });
  };

  const activeSession = sessions.find((session) => session.id === activeSessionId) ?? sessions[0];
  const canAddSession = Boolean(defaultContainerID) && sessions.length < terminalMaxSessionsPerSandbox;
  const activeStatus = activeSession?.status ?? 'idle';
  const activeBusy = activeStatus === 'connecting' || activeStatus === 'reconnecting';
  const activeConnected = activeStatus === 'connected';
  const activeContainerID = activeSession?.containerID || selectedContainerID || defaultContainerID || sandboxID;
  const activeMessage = activeSession?.message || t(`terminal.status.${activeStatus}`);
  const layoutVersion = `${fullscreen}:${windowRect.left}:${windowRect.top}:${windowRect.width}:${windowRect.height}`;

  return (
    <Dialog.Root open={open} onOpenChange={onOpenChange}>
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-40 bg-background/70 backdrop-blur-sm data-[state=open]:animate-fade-in" />
        <Dialog.Content
          className={cn(
            'fixed z-50 flex flex-col overflow-hidden rounded-md border border-border/70 bg-card shadow-2xl',
            fullscreen && 'h-[calc(100vh-1rem)] w-[calc(100vw-1rem)]'
          )}
          onInteractOutside={(e) => e.preventDefault()}
          style={
            fullscreen
              ? { left: terminalWindowMargin, top: terminalWindowMargin }
              : {
                  left: windowRect.left,
                  top: windowRect.top,
                  width: windowRect.width,
                  height: windowRect.height,
                }
          }
        >
          <div
            className={cn(
              'flex min-h-12 items-center gap-3 border-b border-border/70 px-4',
              fullscreen ? 'cursor-default' : 'cursor-move select-none'
            )}
            title={fullscreen ? undefined : t('terminal.actions.drag')}
            onPointerDown={startWindowDrag}
          >
            <Dialog.Title className="max-w-[220px] shrink-0 truncate font-mono text-sm font-semibold">
              {t('terminal.title', { sandboxID })}
            </Dialog.Title>
            <Dialog.Description className="sr-only">{t('terminal.description')}</Dialog.Description>
            <div role="tablist" className="flex min-w-0 flex-1 items-center gap-1 overflow-x-auto py-1">
              {sessions.map((session) => {
                const label = tr('terminal.tabs.label', {
                  container: containerName(session.containerID),
                  index: session.sequence,
                });
                const active = session.id === activeSessionId;
                return (
                  <div
                    key={session.id}
                    className={cn(
                      'flex h-8 min-w-[9rem] max-w-[14rem] items-center rounded-md border border-border bg-background/70 text-xs',
                      active && 'border-primary/70 bg-primary/10 text-foreground'
                    )}
                  >
                    <button
                      type="button"
                      role="tab"
                      aria-selected={active}
                      title={label}
                      className="flex min-w-0 flex-1 items-center gap-2 px-2 text-left"
                      onClick={() => setActiveSessionId(session.id)}
                    >
                      <span
                        className={cn(
                          'h-2 w-2 shrink-0 rounded-full',
                          session.status === 'connected'
                            ? 'bg-cube-ok'
                            : session.status === 'error'
                              ? 'bg-cube-err'
                              : 'bg-cube-warn'
                        )}
                      />
                      <span className="truncate">{label}</span>
                    </button>
                    <button
                      type="button"
                      aria-label={tr('terminal.tabs.close', { label })}
                      title={tr('terminal.tabs.close', { label })}
                      className="flex h-7 w-7 shrink-0 items-center justify-center rounded-sm text-muted-foreground hover:text-foreground"
                      onClick={(event) => {
                        event.stopPropagation();
                        closeSession(session.id);
                      }}
                    >
                      <X size={12} />
                    </button>
                  </div>
                );
              })}
              <Button
                type="button"
                variant="ghost"
                size="icon"
                aria-label={t('terminal.tabs.new')}
                title={t('terminal.tabs.new')}
                onClick={() => addSession()}
                disabled={!canAddSession}
              >
                <Plus size={14} />
              </Button>
            </div>
            {runningContainers.length > 1 ? (
              <select
                value={selectedContainerID || defaultContainerID}
                onChange={(event) => setSelectedContainerID(event.target.value)}
                disabled={!canAddSession}
                className="h-8 max-w-[220px] rounded-md border border-border bg-background px-2 text-xs text-foreground"
              >
                {runningContainers.map((container) => (
                  <option key={container.containerID} value={container.containerID}>
                    {container.name || container.containerID}
                  </option>
                ))}
              </select>
            ) : null}
            <div className="flex items-center gap-1">
              <Button
                type="button"
                variant="ghost"
                size="icon"
                aria-label={t('terminal.actions.decreaseFont')}
                title={t('terminal.actions.decreaseFont')}
                onClick={() => setFontSize((value) => Math.max(10, value - 1))}
              >
                <Minus size={14} />
              </Button>
              <span className="w-7 text-center font-mono text-xs text-muted-foreground">{fontSize}</span>
              <Button
                type="button"
                variant="ghost"
                size="icon"
                aria-label={t('terminal.actions.increaseFont')}
                title={t('terminal.actions.increaseFont')}
                onClick={() => setFontSize((value) => Math.min(20, value + 1))}
              >
                <Plus size={14} />
              </Button>
              <Button
                type="button"
                variant="ghost"
                size="icon"
                aria-label={t('terminal.actions.copy')}
                title={t('terminal.actions.copy')}
                onClick={requestActiveSessionCopy}
                disabled={!activeSession}
              >
                <Copy size={14} />
              </Button>
              <Button
                type="button"
                variant="ghost"
                size="icon"
                aria-label={t('terminal.actions.reconnect')}
                title={t('terminal.actions.reconnect')}
                onClick={requestActiveSessionReconnect}
                disabled={!activeSession || activeBusy}
              >
                <RefreshCw size={14} className={cn(activeBusy && 'animate-spin')} />
              </Button>
              <Button
                type="button"
                variant="ghost"
                size="icon"
                aria-label={fullscreen ? t('terminal.actions.exitFullscreen') : t('terminal.actions.fullscreen')}
                title={fullscreen ? t('terminal.actions.exitFullscreen') : t('terminal.actions.fullscreen')}
                onClick={() => setFullscreen((value) => !value)}
              >
                {fullscreen ? <Minimize2 size={14} /> : <Maximize2 size={14} />}
              </Button>
              <Dialog.Close asChild>
                <Button
                  type="button"
                  variant="ghost"
                  size="icon"
                  aria-label={t('terminal.actions.close')}
                  title={t('terminal.actions.close')}
                >
                  <X size={14} />
                </Button>
              </Dialog.Close>
            </div>
          </div>

          <div className="flex min-h-0 flex-1 flex-col bg-[#09090b]">
            <div className="relative flex min-h-0 flex-1 flex-col">
              {sessions.length > 0 ? (
                sessions.map((session) => (
                  <TerminalSessionPane
                    key={session.id}
                    session={session}
                    active={session.id === activeSessionId}
                    sandboxID={sandboxID}
                    fontSize={fontSize}
                    layoutVersion={layoutVersion}
                    onStatusChange={updateSessionStatus}
                    t={tr}
                  />
                ))
              ) : (
                <div className="flex min-h-0 flex-1 items-center justify-center p-2 text-xs text-zinc-500">
                  {t('terminal.status.idle')}
                </div>
              )}
            </div>
            <div className="flex h-8 items-center justify-between border-t border-zinc-800 px-3 text-xs text-zinc-400">
              <span className="flex min-w-0 items-center gap-2">
                <span
                  className={cn(
                    'h-2 w-2 shrink-0 rounded-full',
                    activeConnected ? 'bg-cube-ok' : activeStatus === 'error' ? 'bg-cube-err' : 'bg-cube-warn'
                  )}
                />
                <span className="truncate">{activeMessage}</span>
              </span>
              <span className="ml-3 shrink-0 font-mono">{activeContainerID}</span>
            </div>
          </div>
          {!fullscreen ? (
            <button
              type="button"
              aria-label={t('terminal.actions.resize')}
              title={t('terminal.actions.resize')}
              className="absolute bottom-0 right-0 h-5 w-5 cursor-nwse-resize touch-none border-b-2 border-r-2 border-zinc-500/70 bg-transparent"
              onPointerDown={startWindowResize}
            />
          ) : null}
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}

function TerminalSessionPane({
  session,
  active,
  sandboxID,
  fontSize,
  layoutVersion,
  onStatusChange,
  t,
}: TerminalSessionPaneProps) {
  const [terminalHostElement, setTerminalHostElement] = useState<HTMLDivElement | null>(null);
  const termRef = useRef<Terminal | null>(null);
  const fitRef = useRef<FitAddon | null>(null);
  const socketRef = useRef<WebSocket | null>(null);
  const socketGenerationRef = useRef(0);
  const pingTimerRef = useRef<number | null>(null);
  const resizeFrameRef = useRef<number | null>(null);
  const resizeTimerRef = useRef<number | null>(null);
  const reconnectTimerRef = useRef<number | null>(null);
  const reconnectAttemptRef = useRef(0);
  const statusRef = useRef<TerminalStatus>('idle');
  const messageRef = useRef('');
  const reconnectTokenRef = useRef(session.reconnectToken);
  const copyTokenRef = useRef(session.copyToken);

  const setTerminalStatus = (
    nextStatus: TerminalStatus,
    nextMessage = '',
    reconnectAttempt = reconnectAttemptRef.current
  ) => {
    statusRef.current = nextStatus;
    messageRef.current = nextMessage;
    onStatusChange(session.id, nextStatus, nextMessage, reconnectAttempt);
  };

  const setTerminalMessage = (nextMessage: string) => {
    messageRef.current = nextMessage;
    onStatusChange(session.id, statusRef.current, nextMessage, reconnectAttemptRef.current);
  };

  const clearPingTimer = () => {
    if (pingTimerRef.current != null) {
      window.clearInterval(pingTimerRef.current);
      pingTimerRef.current = null;
    }
  };

  const clearReconnectTimer = () => {
    if (reconnectTimerRef.current != null) {
      window.clearTimeout(reconnectTimerRef.current);
      reconnectTimerRef.current = null;
    }
  };

  const closeSocket = () => {
    socketGenerationRef.current += 1;
    clearPingTimer();
    const socket = socketRef.current;
    socketRef.current = null;
    if (!socket || socket.readyState === WebSocket.CLOSED) return;
    if (socket.readyState === WebSocket.OPEN) {
      socket.send(JSON.stringify({ type: 'close' }));
    }
    socket.close();
  };

  const cancelScheduledResize = () => {
    if (resizeFrameRef.current != null) {
      window.cancelAnimationFrame(resizeFrameRef.current);
      resizeFrameRef.current = null;
    }
    if (resizeTimerRef.current != null) {
      window.clearTimeout(resizeTimerRef.current);
      resizeTimerRef.current = null;
    }
  };

  const sendResize = () => {
    const term = termRef.current;
    const fit = fitRef.current;
    const socket = socketRef.current;
    if (!term || !fit || !terminalHostElement) return;
    fit.fit();
    if (socket?.readyState === WebSocket.OPEN && term.rows > 0 && term.cols > 0) {
      socket.send(JSON.stringify({ type: 'resize', rows: term.rows, cols: term.cols }));
    }
  };

  const scheduleResize = (delayMs = 100) => {
    cancelScheduledResize();
    if (delayMs <= 0) {
      resizeFrameRef.current = window.requestAnimationFrame(() => {
        resizeFrameRef.current = null;
        sendResize();
      });
      return;
    }
    resizeTimerRef.current = window.setTimeout(() => {
      resizeTimerRef.current = null;
      resizeFrameRef.current = window.requestAnimationFrame(() => {
        resizeFrameRef.current = null;
        sendResize();
      });
    }, delayMs);
  };

  function scheduleReconnect() {
    clearReconnectTimer();
    if (statusRef.current === 'closed' || statusRef.current === 'error') return;

    const nextAttempt = reconnectAttemptRef.current + 1;
    if (nextAttempt > terminalMaxReconnectAttempts) {
      reconnectAttemptRef.current = terminalMaxReconnectAttempts;
      setTerminalStatus('error', t('terminal.status.connectionLost'), terminalMaxReconnectAttempts);
      return;
    }

    reconnectAttemptRef.current = nextAttempt;
    const delayMs = Math.min(
      terminalReconnectBaseDelayMs * 2 ** (nextAttempt - 1),
      terminalReconnectMaxDelayMs
    );
    setTerminalStatus(
      'reconnecting',
      t('terminal.status.reconnecting', { attempt: nextAttempt, max: terminalMaxReconnectAttempts }),
      nextAttempt
    );
    reconnectTimerRef.current = window.setTimeout(() => {
      reconnectTimerRef.current = null;
      void connect(false, true);
    }, delayMs);
  }

  async function connect(resetTerm = true, autoReconnect = false) {
    const term = termRef.current;
    if (!term || !sandboxID) return;

    clearReconnectTimer();
    closeSocket();
    const generation = socketGenerationRef.current + 1;
    socketGenerationRef.current = generation;
    setTerminalStatus(
      autoReconnect ? 'reconnecting' : 'connecting',
      autoReconnect
        ? t('terminal.status.reconnecting', {
            attempt: Math.max(reconnectAttemptRef.current, 1),
            max: terminalMaxReconnectAttempts,
          })
        : t('terminal.status.connecting'),
      reconnectAttemptRef.current
    );
    if (resetTerm) {
      term.reset();
    }

    try {
      const terminalSession = await sandboxApi.createTerminalSession(
        sandboxID,
        session.containerID ? { containerID: session.containerID } : {}
      );
      if (socketGenerationRef.current !== generation) return;
      const socket = new WebSocket(toWebSocketURL(terminalSession.websocketURL));
      socket.binaryType = 'arraybuffer';
      socketRef.current = socket;

      socket.onopen = () => {
        if (socketGenerationRef.current !== generation) return;
        clearReconnectTimer();
        reconnectAttemptRef.current = 0;
        setTerminalStatus('connected', t('terminal.status.connected'), 0);
        scheduleResize(0);
        clearPingTimer();
        pingTimerRef.current = window.setInterval(() => {
          if (socketGenerationRef.current === generation && socket.readyState === WebSocket.OPEN) {
            socket.send(JSON.stringify({ type: 'ping' }));
          }
        }, 30_000);
        term.focus();
      };

      socket.onmessage = (event) => {
        if (socketGenerationRef.current !== generation) return;
        if (typeof event.data === 'string') {
          handleControlFrame(event.data, term, setTerminalStatus, setTerminalMessage, t);
          return;
        }
        if (event.data instanceof ArrayBuffer) {
          term.write(new Uint8Array(event.data));
        }
      };

      socket.onerror = () => {
        if (socketGenerationRef.current !== generation) return;
        setTerminalMessage(t('terminal.status.connectionLost'));
      };

      socket.onclose = (event) => {
        if (socketGenerationRef.current !== generation) return;
        clearPingTimer();
        socketRef.current = null;
        const previousStatus = statusRef.current;
        if (previousStatus === 'error') return;
        if (previousStatus === 'closed') {
          setTerminalStatus('closed', messageRef.current || t('terminal.status.closed'));
          return;
        }
        if (terminalCloseWasAbnormal(event)) {
          const closeMessage = t('terminal.status.connectionLost');
          term.writeln(`\r\n${closeMessage}`);
          scheduleReconnect();
          return;
        }
        setTerminalStatus('closed', t('terminal.status.closed'));
      };
    } catch (error) {
      if (socketGenerationRef.current !== generation) return;
      const rawMessage = error instanceof Error ? error.message : t('terminal.status.error');
      if (autoReconnect && !isTerminalSessionLimitMessage(rawMessage)) {
        scheduleReconnect();
        return;
      }
      const message = terminalDisplayErrorMessage(rawMessage, t);
      setTerminalStatus('error', message);
      term.writeln(`\r\n${message}`);
    }
  }

  const copySelection = async () => {
    const selection = termRef.current?.getSelection();
    if (selection && navigator.clipboard?.writeText) {
      try {
        await navigator.clipboard.writeText(selection);
      } catch {
        // Clipboard access can be unavailable or denied.
      }
    }
  };

  useEffect(() => {
    if (!terminalHostElement) return;

    const term = new Terminal({
      cursorBlink: true,
      convertEol: true,
      fontFamily: '"JetBrains Mono Variable", "JetBrains Mono", monospace',
      fontSize,
      scrollback: 5000,
      theme: {
        background: '#09090b',
        foreground: '#e4e4e7',
        cursor: '#f4f4f5',
        selectionBackground: '#3f3f46',
      },
    });
    const fit = new FitAddon();
    term.loadAddon(fit);
    term.loadAddon(new WebLinksAddon());
    term.open(terminalHostElement);
    termRef.current = term;
    fitRef.current = fit;

    const dataDisposable = term.onData((data) => {
      const socket = socketRef.current;
      if (socket?.readyState === WebSocket.OPEN) {
        socket.send(encoder.encode(data));
      }
    });
    const observer = new ResizeObserver(() => scheduleResize());
    observer.observe(terminalHostElement);
    scheduleResize(0);
    void connect();

    return () => {
      clearReconnectTimer();
      closeSocket();
      cancelScheduledResize();
      observer.disconnect();
      dataDisposable.dispose();
      term.dispose();
      termRef.current = null;
      fitRef.current = null;
      setTerminalStatus('idle', '', 0);
    };
    // The terminal session owns its socket and xterm lifecycle until the tab is closed.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [terminalHostElement]);

  useEffect(() => {
    const term = termRef.current;
    if (!term) return;
    term.options.fontSize = fontSize;
    if (active) scheduleResize(0);
  }, [active, fontSize]);

  useEffect(() => {
    if (active) scheduleResize(80);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [active, layoutVersion]);

  useEffect(() => {
    if (session.reconnectToken === reconnectTokenRef.current) return;
    reconnectTokenRef.current = session.reconnectToken;
    reconnectAttemptRef.current = 0;
    clearReconnectTimer();
    void connect(true, false);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [session.reconnectToken]);

  useEffect(() => {
    if (session.copyToken === copyTokenRef.current) return;
    copyTokenRef.current = session.copyToken;
    void copySelection();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [session.copyToken]);

  return (
    <div
      ref={setTerminalHostElement}
      className={cn('min-h-0 flex-1 p-2 [&_.xterm]:h-full', !active && 'hidden')}
    />
  );
}

function handleControlFrame(
  raw: string,
  term: Terminal,
  setStatus: (status: TerminalStatus, message?: string, reconnectAttempt?: number) => void,
  setMessage: (message: string) => void,
  t: (key: string, options?: Record<string, unknown>) => string
) {
  let frame: TerminalControlFrame;
  try {
    frame = JSON.parse(raw);
  } catch {
    const message = t('terminal.status.protocolError');
    console.warn('Ignoring non-JSON terminal control frame', raw);
    setStatus('error', message);
    term.writeln(`\r\n${message}`);
    return;
  }

  switch (frame.type) {
    case 'status':
      setMessage(frame.message === 'connected' ? t('terminal.status.connected') : frame.message || '');
      break;
    case 'error': {
      const message = terminalDisplayErrorMessage(frame.message, t);
      setStatus('error', message);
      term.writeln(`\r\n${message}`);
      break;
    }
    case 'exit':
      setStatus('closed', t('terminal.status.exited', { code: frame.exitCode ?? 0 }), 0);
      break;
  }
}

function toWebSocketURL(path: string): string {
  if (/^wss?:\/\//i.test(path)) return path;
  const protocol = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
  const normalized = path.startsWith('/') ? path : `/${path}`;
  return `${protocol}//${window.location.host}${normalized}`;
}

function terminalCloseWasAbnormal(event: CloseEvent): boolean {
  if (event.wasClean) return false;
  return !terminalCleanCloseCodes.has(event.code);
}

function terminalSessionIsActive(status: TerminalStatus): boolean {
  return status === 'connecting' || status === 'reconnecting' || status === 'connected';
}

function terminalDisplayErrorMessage(
  message: string | undefined,
  t: (key: string, options?: Record<string, unknown>) => string
): string {
  if (isTerminalSessionLimitMessage(message)) {
    return t('terminal.status.sessionLimit');
  }
  return message || t('terminal.status.error');
}

function isTerminalSessionLimitMessage(message: string | undefined): boolean {
  return /session limit|too many terminal sessions|max(?:imum)? terminal sessions/i.test(message ?? '');
}

function defaultTerminalWindowRect(): TerminalWindowRect {
  if (typeof window === 'undefined') {
    return {
      width: terminalWindowDefaultWidth,
      height: terminalWindowDefaultHeight,
      left: terminalWindowMargin,
      top: terminalWindowMargin,
    };
  }
  const viewportWidth = window.innerWidth;
  const viewportHeight = window.innerHeight;
  const width = Math.min(terminalWindowDefaultWidth, Math.max(320, viewportWidth - 32));
  const height = Math.min(terminalWindowDefaultHeight, Math.max(320, viewportHeight - 32));
  return clampTerminalWindowRect({
    width,
    height,
    left: Math.round((viewportWidth - width) / 2),
    top: Math.round((viewportHeight - height) / 2),
  });
}

function clampTerminalWindowRect(rect: TerminalWindowRect): TerminalWindowRect {
  if (typeof window === 'undefined') return rect;
  const maxWidth = Math.max(320, window.innerWidth - terminalWindowMargin * 2);
  const maxHeight = Math.max(320, window.innerHeight - terminalWindowMargin * 2);
  const minWidth = Math.min(terminalWindowMinWidth, maxWidth);
  const minHeight = Math.min(terminalWindowMinHeight, maxHeight);
  const width = Math.min(Math.max(rect.width, minWidth), maxWidth);
  const height = Math.min(Math.max(rect.height, minHeight), maxHeight);
  return {
    width,
    height,
    left: Math.min(Math.max(rect.left, terminalWindowMargin), window.innerWidth - width - terminalWindowMargin),
    top: Math.min(Math.max(rect.top, terminalWindowMargin), window.innerHeight - height - terminalWindowMargin),
  };
}

function isInteractiveDragTarget(target: EventTarget): boolean {
  return target instanceof Element && Boolean(target.closest('button, select, input, textarea, a'));
}
