// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 Tencent. All rights reserved.

import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import SandboxDetailPage from './SandboxDetail';
import { sandboxApi } from '@/api/client';

const pageMocks = vi.hoisted(() => ({
  get: vi.fn(),
  logs: vi.fn(),
  kill: vi.fn(),
  pause: vi.fn(),
  resume: vi.fn(),
}));

vi.mock('@/api/client', () => ({
  sandboxApi: pageMocks,
}));

vi.mock('@/components/TerminalDialog', () => ({
  TerminalDialog: ({
    open,
    onSessionActiveChange,
  }: {
    open: boolean;
    onSessionActiveChange?: (active: boolean) => void;
  }) => (
    <div data-testid="terminal-dialog-open">
      {String(open)}
      <button type="button" onClick={() => onSessionActiveChange?.(true)}>
        Mark terminal active
      </button>
      <button type="button" onClick={() => onSessionActiveChange?.(false)}>
        Mark terminal inactive
      </button>
    </div>
  ),
}));

vi.mock('react-i18next', () => ({
  useTranslation: () => ({
    t: (key: string, options?: Record<string, unknown>) => {
      const values: Record<string, string> = {
        'actions.terminal': 'Open Terminal',
        'actions.resume': 'Resume',
        'actions.pause': 'Pause',
        'actions.kill': 'Kill',
        'terminal.unavailable': 'Terminal unavailable',
        'terminal.closeBeforePause': 'Close terminal before pause',
        started: `Started ${options?.time ?? ''}`,
        resources: 'Resources',
        runtime: 'Runtime',
        runtimeDesc: 'Runtime details',
        metadata: 'Metadata',
        noMetadata: 'No metadata',
        logs: 'Logs',
        logsDesc: 'Recent logs',
        logsEntries: 'entries',
        logsRefresh: 'Refresh logs',
        logsLoading: 'Loading logs',
        logsEmpty: 'No logs',
        'fields.vcpu': 'vCPU',
        'fields.memory': 'Memory',
        'fields.client': 'Client',
        'fields.alias': 'Alias',
        'fields.started': 'Started',
        'fields.domain': 'Domain',
        'fields.state': 'State',
        'fields.envd': 'envd',
      };
      return values[key] ?? key;
    },
  }),
}));

const sandboxDetail = (overrides: Record<string, unknown> = {}) => ({
  sandboxID: 'sandbox-1',
  templateID: 'template-1',
  state: 'running',
  startedAt: '2026-07-02T00:00:00Z',
  metadata: {},
  containers: [
    {
      containerID: 'sandbox-1',
      name: 'main',
      status: 1,
      state: 'running',
      image: 'image-1',
      type: 'sandbox',
    },
  ],
  ...overrides,
});

function renderSandboxDetail(detail: Record<string, unknown>) {
  const queryClient = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  });
  pageMocks.get.mockResolvedValue(detail);
  pageMocks.logs.mockResolvedValue({ logs: [] });

  return render(
    <QueryClientProvider client={queryClient}>
      <MemoryRouter initialEntries={['/sandboxes/sandbox-1']}>
        <Routes>
          <Route path="/sandboxes/:sandboxID" element={<SandboxDetailPage />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>
  );
}

beforeEach(() => {
  pageMocks.get.mockReset();
  pageMocks.logs.mockReset();
  pageMocks.kill.mockReset();
  pageMocks.pause.mockReset();
  pageMocks.resume.mockReset();
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe('SandboxDetailPage terminal entry', () => {
  it('enables the terminal entry for a running sandbox with a running container', async () => {
    renderSandboxDetail(sandboxDetail());

    await waitFor(() =>
      expect(screen.getByRole('button', { name: /open terminal/i })).toBeEnabled()
    );

    const button = screen.getByRole('button', { name: /open terminal/i });
    fireEvent.click(button);

    await waitFor(() =>
      expect(screen.getByTestId('terminal-dialog-open')).toHaveTextContent('true')
    );
  });

  it('disables the terminal entry when the sandbox is not running', async () => {
    renderSandboxDetail(sandboxDetail({ state: 'paused' }));

    const button = await screen.findByRole('button', { name: /open terminal/i });

    expect(button).toBeDisabled();
    expect(button).toHaveAttribute('title', 'Terminal unavailable');
  });

  it('disables the terminal entry when no container is running', async () => {
    renderSandboxDetail(
      sandboxDetail({
        containers: [
          {
            containerID: 'sandbox-1',
            name: 'main',
            status: 0,
            state: 'stopped',
            image: 'image-1',
            type: 'sandbox',
          },
        ],
      })
    );

    const button = await screen.findByRole('button', { name: /open terminal/i });

    expect(button).toBeDisabled();
    expect(button).toHaveAttribute('title', 'Terminal unavailable');
  });

  it('disables the terminal entry when container metadata is empty', async () => {
    renderSandboxDetail(sandboxDetail({ containers: [] }));

    const button = await screen.findByRole('button', { name: /open terminal/i });

    expect(button).toBeDisabled();
    expect(button).toHaveAttribute('title', 'Terminal unavailable');
  });

  it('keeps pause enabled while the terminal dialog is open but inactive', async () => {
    pageMocks.pause.mockResolvedValue(undefined);
    renderSandboxDetail(sandboxDetail());

    const terminalButton = await screen.findByRole('button', { name: /open terminal/i });
    await waitFor(() => expect(terminalButton).toBeEnabled());
    fireEvent.click(terminalButton);

    await waitFor(() =>
      expect(screen.getByTestId('terminal-dialog-open')).toHaveTextContent('true')
    );
    expect(screen.getByRole('button', { name: /^pause$/i })).toBeEnabled();
  });

  it('disables pause only while a terminal session is active', async () => {
    pageMocks.pause.mockResolvedValue(undefined);
    renderSandboxDetail(sandboxDetail());

    const terminalButton = await screen.findByRole('button', { name: /open terminal/i });
    await waitFor(() => expect(terminalButton).toBeEnabled());
    fireEvent.click(terminalButton);
    fireEvent.click(screen.getByRole('button', { name: /mark terminal active/i }));

    await waitFor(() =>
      expect(screen.getByRole('button', { name: /^pause$/i })).toBeDisabled()
    );
    const pauseButton = screen.getByRole('button', { name: /^pause$/i });
    expect(pauseButton).toHaveAttribute('title', 'Close terminal before pause');

    fireEvent.click(pauseButton);
    expect(pageMocks.pause).not.toHaveBeenCalled();

    fireEvent.click(screen.getByRole('button', { name: /mark terminal inactive/i }));
    await waitFor(() => expect(pauseButton).toBeEnabled());
  });
});
