// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 Tencent. All rights reserved.

import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { TerminalDialog } from './TerminalDialog';
import { sandboxApi, type SandboxContainer } from '@/api/client';

const terminalMocks = vi.hoisted(() => {
  const instances: Array<{
    rows: number;
    cols: number;
    options: Record<string, unknown>;
    writes: string[];
    emitData(data: string): void;
    write(data: Uint8Array | string): void;
    writeln(data: string): void;
    reset: ReturnType<typeof vi.fn>;
    focus: ReturnType<typeof vi.fn>;
    dispose: ReturnType<typeof vi.fn>;
    getSelection: ReturnType<typeof vi.fn>;
  }> = [];

  return {
    instances,
    createTerminalSession: vi.fn(),
    Terminal: class {
      rows = 24;
      cols = 80;
      options: Record<string, unknown>;
      writes: string[] = [];
      private dataHandlers: Array<(data: string) => void> = [];

      constructor(options: Record<string, unknown>) {
        this.options = options;
        instances.push(this);
      }

      loadAddon() {}

      open(host: HTMLElement) {
        const element = document.createElement('div');
        element.className = 'xterm';
        host.appendChild(element);
      }

      onData(handler: (data: string) => void) {
        this.dataHandlers.push(handler);
        return { dispose: vi.fn() };
      }

      emitData(data: string) {
        this.dataHandlers.forEach((handler) => handler(data));
      }

      write(data: Uint8Array | string) {
        this.writes.push(typeof data === 'string' ? data : new TextDecoder().decode(data));
      }

      writeln(data: string) {
        this.writes.push(data);
      }

      reset = vi.fn();
      focus = vi.fn();
      dispose = vi.fn();
      getSelection = vi.fn(() => '');
    },
  };
});

vi.mock('@/api/client', () => ({
  sandboxApi: {
    createTerminalSession: terminalMocks.createTerminalSession,
  },
}));

vi.mock('react-i18next', () => ({
  useTranslation: () => ({
    t: (key: string, options?: Record<string, unknown>) => {
      const values: Record<string, string> = {
        'terminal.title': `Terminal ${options?.sandboxID ?? ''}`,
        'terminal.description': 'Interactive shell',
        'terminal.status.idle': 'Idle',
        'terminal.status.connecting': 'Connecting',
        'terminal.status.connected': 'Connected',
        'terminal.status.closed': 'Closed',
        'terminal.status.error': 'Error',
        'terminal.status.connectionLost': 'Terminal connection lost. Reconnect to try again.',
        'terminal.status.reconnecting': `Connection lost, reconnecting... (${options?.attempt}/${options?.max})`,
        'terminal.status.sessionLimit': 'Terminal session limit reached. Close another terminal and retry.',
        'terminal.status.protocolError': 'Protocol error',
        'terminal.status.exited': `Exited ${options?.code ?? 0}`,
        'terminal.tabs.new': 'New terminal session',
        'terminal.tabs.close': `Close ${options?.label ?? ''}`,
        'terminal.tabs.label': `${options?.container ?? ''} #${options?.index ?? ''}`,
        'terminal.actions.decreaseFont': 'Decrease font',
        'terminal.actions.increaseFont': 'Increase font',
        'terminal.actions.copy': 'Copy',
        'terminal.actions.reconnect': 'Reconnect',
        'terminal.actions.fullscreen': 'Fullscreen',
        'terminal.actions.exitFullscreen': 'Exit fullscreen',
        'terminal.actions.drag': 'Drag terminal window',
        'terminal.actions.resize': 'Resize terminal window',
        'terminal.actions.close': 'Close',
      };
      return values[key] ?? key;
    },
  }),
}));

vi.mock('@xterm/addon-fit', () => ({
  FitAddon: class {
    fit = vi.fn();
  },
}));

vi.mock('@xterm/addon-web-links', () => ({
  WebLinksAddon: class {},
}));

vi.mock('@xterm/xterm', () => ({
  Terminal: terminalMocks.Terminal,
}));

class MockWebSocket {
  static CONNECTING = 0;
  static OPEN = 1;
  static CLOSED = 3;
  static instances: MockWebSocket[] = [];

  binaryType = '';
  readyState = MockWebSocket.CONNECTING;
  sent: unknown[] = [];
  onopen: (() => void) | null = null;
  onmessage: ((event: MessageEvent) => void) | null = null;
  onerror: (() => void) | null = null;
  onclose: ((event: CloseEvent) => void) | null = null;

  constructor(public url: string) {
    MockWebSocket.instances.push(this);
  }

  send(data: unknown) {
    this.sent.push(data);
  }

  close(init: Partial<CloseEvent> = {}) {
    this.readyState = MockWebSocket.CLOSED;
    this.onclose?.(closeEvent(init));
  }

  open() {
    this.readyState = MockWebSocket.OPEN;
    this.onopen?.();
  }

  message(data: string | ArrayBuffer) {
    this.onmessage?.(new MessageEvent('message', { data }));
  }
}

function closeEvent(init: Partial<CloseEvent> = {}): CloseEvent {
  const event = new Event('close') as CloseEvent;
  Object.defineProperties(event, {
    code: { value: init.code ?? 1000 },
    reason: { value: init.reason ?? '' },
    wasClean: { value: init.wasClean ?? true },
  });
  return event;
}

const sandboxContainer = (overrides: Partial<SandboxContainer> = {}): SandboxContainer => ({
  containerID: 'sandbox-1',
  name: 'main',
  status: 1,
  state: 'running',
  image: 'test-image',
  type: 'sandbox',
  ...overrides,
});

function pointerEvent(type: string, clientX: number, clientY: number) {
  const event = new Event(type, { bubbles: true, cancelable: true });
  Object.defineProperties(event, {
    clientX: { value: clientX },
    clientY: { value: clientY },
    pointerId: { value: 1 },
  });
  return event;
}

beforeEach(() => {
  terminalMocks.instances.length = 0;
  terminalMocks.createTerminalSession.mockReset();
  terminalMocks.createTerminalSession
    .mockResolvedValueOnce({
      sessionID: 'session-1',
      ticket: 'ticket-1',
      websocketURL: '/cubeapi/v1/sandboxes/sandbox-1/terminal/ws?ticket=ticket-1',
      expiresAt: '2026-07-02T00:00:00Z',
    })
    .mockResolvedValue({
      sessionID: 'session-2',
      ticket: 'ticket-2',
      websocketURL: '/cubeapi/v1/sandboxes/sandbox-1/terminal/ws?ticket=ticket-2',
      expiresAt: '2026-07-02T00:01:00Z',
    });
  MockWebSocket.instances.length = 0;
  vi.stubGlobal('WebSocket', MockWebSocket);
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe('TerminalDialog', () => {
  it('opens a terminal session, sends resize, and bridges terminal I/O', async () => {
    const onSessionActiveChange = vi.fn();
    render(
      <TerminalDialog
        open
        onOpenChange={vi.fn()}
        onSessionActiveChange={onSessionActiveChange}
        sandboxID="sandbox-1"
        containers={[sandboxContainer()]}
      />
    );

    await waitFor(() =>
      expect(sandboxApi.createTerminalSession).toHaveBeenCalledWith('sandbox-1', {
        containerID: 'sandbox-1',
      })
    );

    const socket = MockWebSocket.instances[0];
    expect(socket.url).toBe('ws://localhost/cubeapi/v1/sandboxes/sandbox-1/terminal/ws?ticket=ticket-1');
    socket.open();

    await waitFor(() =>
      expect(socket.sent).toContainEqual(JSON.stringify({ type: 'resize', rows: 24, cols: 80 }))
    );

    const terminal = terminalMocks.instances[0];
    terminal.emitData('ls\r');
    expect(new TextDecoder().decode(socket.sent.at(-1) as Uint8Array)).toBe('ls\r');

    const output = new window.ArrayBuffer(6);
    new Uint8Array(output).set(new TextEncoder().encode('output'));
    socket.message(output);
    await waitFor(() => expect(terminal.writes).toContain('output'));

    socket.message(JSON.stringify({ type: 'exit', exitCode: 0 }));
    await waitFor(() => expect(screen.getByText('Exited 0')).toBeInTheDocument());
    expect(onSessionActiveChange).toHaveBeenLastCalledWith(false);
  });

  it('shows only running containers and reconnects with a fresh ticket', async () => {
    render(
      <TerminalDialog
        open
        onOpenChange={vi.fn()}
        sandboxID="sandbox-1"
        containers={[
          sandboxContainer(),
          sandboxContainer({ containerID: 'helper-1', name: 'helper', type: 'helper' }),
          sandboxContainer({ containerID: 'stopped-1', name: 'stopped', state: 'stopped', status: 0 }),
        ]}
      />
    );

    await waitFor(() => expect(sandboxApi.createTerminalSession).toHaveBeenCalledTimes(1));
    expect(screen.getByRole('option', { name: 'main' })).toBeInTheDocument();
    expect(screen.getByRole('option', { name: 'helper' })).toBeInTheDocument();
    expect(screen.queryByRole('option', { name: 'stopped' })).not.toBeInTheDocument();

    MockWebSocket.instances[0].open();
    await waitFor(() => expect(screen.getByText('Connected')).toBeInTheDocument());
    const reconnect = screen.getByTitle('Reconnect');
    await waitFor(() => expect(reconnect).not.toBeDisabled());
    fireEvent.click(reconnect);

    await waitFor(() => expect(sandboxApi.createTerminalSession).toHaveBeenCalledTimes(2));
    expect(MockWebSocket.instances[1].url).toBe(
      'ws://localhost/cubeapi/v1/sandboxes/sandbox-1/terminal/ws?ticket=ticket-2'
    );
  });

  it('treats non-JSON text frames as protocol errors', async () => {
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    const onSessionActiveChange = vi.fn();
    render(
      <TerminalDialog
        open
        onOpenChange={vi.fn()}
        onSessionActiveChange={onSessionActiveChange}
        sandboxID="sandbox-1"
        containers={[sandboxContainer()]}
      />
    );

    await waitFor(() => expect(sandboxApi.createTerminalSession).toHaveBeenCalledTimes(1));
    const socket = MockWebSocket.instances[0];
    socket.open();
    socket.message('not-json');

    await waitFor(() => expect(screen.getByText('Protocol error')).toBeInTheDocument());
    expect(terminalMocks.instances[0].writes).toContain('\r\nProtocol error');
    expect(onSessionActiveChange).toHaveBeenLastCalledWith(false);
    expect(warn).toHaveBeenCalledWith('Ignoring non-JSON terminal control frame', 'not-json');
    warn.mockRestore();
  });

  it('shows terminal error control frames visibly', async () => {
    const onSessionActiveChange = vi.fn();
    render(
      <TerminalDialog
        open
        onOpenChange={vi.fn()}
        onSessionActiveChange={onSessionActiveChange}
        sandboxID="sandbox-1"
        containers={[sandboxContainer()]}
      />
    );

    await waitFor(() => expect(sandboxApi.createTerminalSession).toHaveBeenCalledTimes(1));
    const socket = MockWebSocket.instances[0];
    socket.open();
    socket.message(JSON.stringify({ type: 'error', message: 'terminal connection lost; reconnect to try again' }));

    await waitFor(() =>
      expect(screen.getByText('terminal connection lost; reconnect to try again')).toBeInTheDocument()
    );
    expect(terminalMocks.instances[0].writes).toContain(
      '\r\nterminal connection lost; reconnect to try again'
    );
    expect(onSessionActiveChange).toHaveBeenLastCalledWith(false);
  });

  it('automatically reconnects when the websocket closes abnormally while connected', async () => {
    render(
      <TerminalDialog
        open
        onOpenChange={vi.fn()}
        sandboxID="sandbox-1"
        containers={[sandboxContainer()]}
      />
    );

    await waitFor(() => expect(sandboxApi.createTerminalSession).toHaveBeenCalledTimes(1));
    const socket = MockWebSocket.instances[0];
    socket.open();
    await waitFor(() => expect(screen.getByText('Connected')).toBeInTheDocument());
    vi.useFakeTimers();
    act(() => {
      socket.close({ code: 1006, wasClean: false });
    });

    expect(screen.getByText('Connection lost, reconnecting... (1/5)')).toBeInTheDocument();
    expect(terminalMocks.instances[0].writes).toContain(
      '\r\nTerminal connection lost. Reconnect to try again.'
    );
    act(() => {
      vi.advanceTimersByTime(1000);
    });
    vi.useRealTimers();

    await waitFor(() => expect(sandboxApi.createTerminalSession).toHaveBeenCalledTimes(2));
    expect(MockWebSocket.instances[1].url).toBe(
      'ws://localhost/cubeapi/v1/sandboxes/sandbox-1/terminal/ws?ticket=ticket-2'
    );
  });

  it('opens multiple terminal tabs and closes only the selected tab', async () => {
    render(
      <TerminalDialog
        open
        onOpenChange={vi.fn()}
        sandboxID="sandbox-1"
        containers={[
          sandboxContainer(),
          sandboxContainer({ containerID: 'helper-1', name: 'helper', type: 'helper' }),
        ]}
      />
    );

    await waitFor(() => expect(sandboxApi.createTerminalSession).toHaveBeenCalledTimes(1));
    expect(screen.getByRole('tab', { name: 'main #1' })).toHaveAttribute('aria-selected', 'true');

    fireEvent.change(screen.getByRole('combobox'), { target: { value: 'helper-1' } });
    fireEvent.click(screen.getByTitle('New terminal session'));

    await waitFor(() =>
      expect(sandboxApi.createTerminalSession).toHaveBeenLastCalledWith('sandbox-1', {
        containerID: 'helper-1',
      })
    );
    expect(screen.getByRole('tab', { name: 'helper #2' })).toHaveAttribute('aria-selected', 'true');
    expect(MockWebSocket.instances).toHaveLength(2);

    MockWebSocket.instances[0].open();
    MockWebSocket.instances[1].open();
    terminalMocks.instances[0].emitData('one\r');
    terminalMocks.instances[1].emitData('two\r');

    expect(new TextDecoder().decode(MockWebSocket.instances[0].sent.at(-1) as Uint8Array)).toBe('one\r');
    expect(new TextDecoder().decode(MockWebSocket.instances[1].sent.at(-1) as Uint8Array)).toBe('two\r');

    fireEvent.click(screen.getByTitle('Close helper #2'));

    await waitFor(() => expect(screen.queryByRole('tab', { name: 'helper #2' })).not.toBeInTheDocument());
    expect(screen.getByRole('tab', { name: 'main #1' })).toHaveAttribute('aria-selected', 'true');
    expect(MockWebSocket.instances[1].sent).toContainEqual(JSON.stringify({ type: 'close' }));
  });

  it('does not recreate a session after closing the last terminal tab', async () => {
    render(
      <TerminalDialog
        open
        onOpenChange={vi.fn()}
        sandboxID="sandbox-1"
        containers={[sandboxContainer()]}
      />
    );

    await waitFor(() => expect(sandboxApi.createTerminalSession).toHaveBeenCalledTimes(1));
    const socket = MockWebSocket.instances[0];
    socket.open();

    fireEvent.click(screen.getByTitle('Close main #1'));

    await waitFor(() => expect(screen.queryByRole('tab', { name: 'main #1' })).not.toBeInTheDocument());
    expect(sandboxApi.createTerminalSession).toHaveBeenCalledTimes(1);
    expect(MockWebSocket.instances).toHaveLength(1);
    expect(socket.sent).toContainEqual(JSON.stringify({ type: 'close' }));
  });

  it('keeps normal close distinct from terminal exit', async () => {
    render(
      <TerminalDialog
        open
        onOpenChange={vi.fn()}
        sandboxID="sandbox-1"
        containers={[sandboxContainer()]}
      />
    );

    await waitFor(() => expect(sandboxApi.createTerminalSession).toHaveBeenCalledTimes(1));
    const socket = MockWebSocket.instances[0];
    socket.open();
    await waitFor(() => expect(screen.getByText('Connected')).toBeInTheDocument());
    socket.close({ code: 1000, wasClean: true });

    await waitFor(() => expect(screen.getByText('Closed')).toBeInTheDocument());
    expect(screen.queryByText('Terminal connection lost. Reconnect to try again.')).not.toBeInTheDocument();
  });

  it('supports dragging and resizing the terminal window', async () => {
    Object.defineProperty(window, 'innerWidth', { configurable: true, writable: true, value: 1400 });
    Object.defineProperty(window, 'innerHeight', { configurable: true, writable: true, value: 900 });

    render(
      <TerminalDialog
        open
        onOpenChange={vi.fn()}
        sandboxID="sandbox-1"
        containers={[sandboxContainer()]}
      />
    );

    await waitFor(() => expect(sandboxApi.createTerminalSession).toHaveBeenCalledTimes(1));
    const dragHandle = screen.getByTitle('Drag terminal window');
    const dialog = dragHandle.parentElement as HTMLElement;
    const initialLeft = Number(dialog.style.left.replace('px', ''));
    const initialTop = Number(dialog.style.top.replace('px', ''));
    const initialWidth = Number(dialog.style.width.replace('px', ''));
    const initialHeight = Number(dialog.style.height.replace('px', ''));

    fireEvent(dragHandle, pointerEvent('pointerdown', 100, 100));
    fireEvent(document, pointerEvent('pointermove', 140, 125));
    fireEvent(document, pointerEvent('pointerup', 140, 125));

    await waitFor(() => expect(dialog.style.left).toBe(`${initialLeft + 40}px`));
    expect(dialog.style.top).toBe(`${initialTop + 25}px`);

    const resizeHandle = screen.getByLabelText('Resize terminal window');
    fireEvent(resizeHandle, pointerEvent('pointerdown', 200, 200));
    fireEvent(document, pointerEvent('pointermove', 290, 260));
    fireEvent(document, pointerEvent('pointerup', 290, 260));

    await waitFor(() => expect(dialog.style.width).toBe(`${initialWidth + 90}px`));
    expect(dialog.style.height).toBe(`${initialHeight + 60}px`);
  });
});
