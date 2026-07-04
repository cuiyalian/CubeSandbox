// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 Tencent. All rights reserved.

import { useEffect, useMemo, useRef, useState, type PointerEvent as ReactPointerEvent } from 'react';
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

type TerminalStatus = 'idle' | 'connecting' | 'connected' | 'closed' | 'error';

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

const encoder = new TextEncoder();
const closeReleaseTimeoutMs = 15_000;
const terminalWindowMargin = 8;
const terminalWindowMinWidth = 560;
const terminalWindowMinHeight = 360;
const terminalWindowDefaultWidth = 1080;
const terminalWindowDefaultHeight = 720;

export function TerminalDialog({
  open,
  onOpenChange,
  onSessionActiveChange,
  sandboxID,
  containers = [],
}: TerminalDialogProps) {
  const { t } = useTranslation('sandboxDetail');
  const tr = (key: string, options?: Record<string, unknown>) => t(key as any, options as any);
  const [terminalHostElement, setTerminalHostElement] = useState<HTMLDivElement | null>(null);
  const termRef = useRef<Terminal | null>(null);
  const fitRef = useRef<FitAddon | null>(null);
  const socketRef = useRef<WebSocket | null>(null);
  const socketGenerationRef = useRef(0);
  const pingTimerRef = useRef<number | null>(null);
  const resizeFrameRef = useRef<number | null>(null);
  const resizeTimerRef = useRef<number | null>(null);
  const [status, setStatus] = useState<TerminalStatus>('idle');
  const [message, setMessage] = useState('');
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

  useEffect(() => {
    if (open) {
      setSelectedContainerID((current) => current || defaultContainerID);
    }
  }, [defaultContainerID, open]);

  const clearPingTimer = () => {
    if (pingTimerRef.current != null) {
      window.clearInterval(pingTimerRef.current);
      pingTimerRef.current = null;
    }
  };

  const closeSocket = () => {
    const closeGeneration = socketGenerationRef.current + 1;
    socketGenerationRef.current = closeGeneration;
    clearPingTimer();
    const socket = socketRef.current;
    socketRef.current = null;
    if (!socket) {
      onSessionActiveChange?.(false);
      return;
    }
    const releaseSession = () => {
      if (socketGenerationRef.current === closeGeneration) {
        onSessionActiveChange?.(false);
      }
    };
    if (socket.readyState === WebSocket.CLOSED) {
      releaseSession();
      return;
    }
    const releaseTimer = window.setTimeout(releaseSession, closeReleaseTimeoutMs);
    const previousOnClose = socket.onclose;
    socket.onclose = (event) => {
      window.clearTimeout(releaseTimer);
      previousOnClose?.call(socket, event);
      releaseSession();
    };
    if (socket && socket.readyState === WebSocket.OPEN) {
      socket.send(JSON.stringify({ type: 'close' }));
      socket.close();
    } else {
      socket.close();
    }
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
    if (!term || !fit) return;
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

  const connect = async () => {
    const term = termRef.current;
    if (!term || !sandboxID) return;

    closeSocket();
    const generation = socketGenerationRef.current + 1;
    socketGenerationRef.current = generation;
    onSessionActiveChange?.(true);
    setStatus('connecting');
    setMessage(t('terminal.status.connecting'));
    term.reset();

    try {
      const containerID = selectedContainerID || defaultContainerID;
      const session = await sandboxApi.createTerminalSession(
        sandboxID,
        containerID ? { containerID } : {}
      );
      if (socketGenerationRef.current !== generation) return;
      const socket = new WebSocket(toWebSocketURL(session.websocketURL));
      socket.binaryType = 'arraybuffer';
      socketRef.current = socket;

      socket.onopen = () => {
        if (socketGenerationRef.current !== generation) return;
        setStatus('connected');
        setMessage(t('terminal.status.connected'));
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
          handleControlFrame(event.data, term, setStatus, setMessage, tr, onSessionActiveChange);
          return;
        }
        if (event.data instanceof ArrayBuffer) {
          term.write(new Uint8Array(event.data));
          return;
        }
      };

      socket.onerror = () => {
        if (socketGenerationRef.current !== generation) return;
        onSessionActiveChange?.(false);
        setStatus('error');
        setMessage(t('terminal.status.error'));
      };

      socket.onclose = () => {
        if (socketGenerationRef.current !== generation) return;
        clearPingTimer();
        socketRef.current = null;
        onSessionActiveChange?.(false);
        setStatus((current) => (current === 'error' ? current : 'closed'));
        setMessage((current) => current || t('terminal.status.closed'));
      };
    } catch (error) {
      if (socketGenerationRef.current !== generation) return;
      onSessionActiveChange?.(false);
      setStatus('error');
      setMessage(error instanceof Error ? error.message : t('terminal.status.error'));
    }
  };

  useEffect(() => {
    if (!open || !terminalHostElement) return;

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
      closeSocket();
      cancelScheduledResize();
      observer.disconnect();
      dataDisposable.dispose();
      term.dispose();
      termRef.current = null;
      fitRef.current = null;
      setStatus('idle');
      setMessage('');
    };
    // The terminal lifecycle is bound to dialog open/close. Reconnect handles
    // container changes explicitly so it does not recreate the xterm instance.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, terminalHostElement]);

  useEffect(() => {
    const term = termRef.current;
    if (!term) return;
    term.options.fontSize = fontSize;
    scheduleResize(0);
  }, [fontSize]);

  useEffect(() => {
    if (open) scheduleResize(80);
  }, [fullscreen, open, windowRect]);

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
      scheduleResize(0);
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
      scheduleResize(0);
    };
    document.addEventListener('pointermove', onPointerMove);
    document.addEventListener('pointerup', onPointerUp, { once: true });
  };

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

  const connected = status === 'connected';
  const busy = status === 'connecting';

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
            <div className="min-w-0 flex-1">
              <Dialog.Title className="truncate font-mono text-sm font-semibold">
                {t('terminal.title', { sandboxID })}
              </Dialog.Title>
              <Dialog.Description className="sr-only">{t('terminal.description')}</Dialog.Description>
            </div>
            {runningContainers.length > 1 ? (
              <select
                value={selectedContainerID || defaultContainerID}
                onChange={(event) => setSelectedContainerID(event.target.value)}
                disabled={connected || busy}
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
                onClick={copySelection}
              >
                <Copy size={14} />
              </Button>
              <Button
                type="button"
                variant="ghost"
                size="icon"
                aria-label={t('terminal.actions.reconnect')}
                title={t('terminal.actions.reconnect')}
                onClick={() => void connect()}
                disabled={busy}
              >
                <RefreshCw size={14} className={cn(busy && 'animate-spin')} />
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
            <div ref={setTerminalHostElement} className="min-h-0 flex-1 p-2 [&_.xterm]:h-full" />
            <div className="flex h-8 items-center justify-between border-t border-zinc-800 px-3 text-xs text-zinc-400">
              <span className="flex items-center gap-2">
                <span
                  className={cn(
                    'h-2 w-2 rounded-full',
                    connected ? 'bg-cube-ok' : status === 'error' ? 'bg-cube-err' : 'bg-cube-warn'
                  )}
                />
                {message || t(`terminal.status.${status}`)}
              </span>
              <span className="font-mono">{selectedContainerID || defaultContainerID || sandboxID}</span>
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

function handleControlFrame(
  raw: string,
  term: Terminal,
  setStatus: (status: TerminalStatus) => void,
  setMessage: (message: string) => void,
  t: (key: string, options?: Record<string, unknown>) => string,
  onSessionActiveChange?: (active: boolean) => void
) {
  let frame: TerminalControlFrame;
  try {
    frame = JSON.parse(raw);
  } catch {
    const message = t('terminal.status.protocolError');
    console.warn('Ignoring non-JSON terminal control frame', raw);
    onSessionActiveChange?.(false);
    setStatus('error');
    setMessage(message);
    term.writeln(`\r\n${message}`);
    return;
  }

  switch (frame.type) {
    case 'status':
      setMessage(frame.message || '');
      break;
    case 'error':
      onSessionActiveChange?.(false);
      setStatus('error');
      setMessage(frame.message || t('terminal.status.error'));
      term.writeln(`\r\n${frame.message || t('terminal.status.error')}`);
      break;
    case 'exit':
      onSessionActiveChange?.(false);
      setStatus('closed');
      setMessage(t('terminal.status.exited', { code: frame.exitCode ?? 0 }));
      break;
  }
}

function toWebSocketURL(path: string): string {
  if (/^wss?:\/\//i.test(path)) return path;
  const protocol = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
  const normalized = path.startsWith('/') ? path : `/${path}`;
  return `${protocol}//${window.location.host}${normalized}`;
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
