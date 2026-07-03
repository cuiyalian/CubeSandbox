// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 Tencent. All rights reserved.

import { describe, expect, it } from 'vitest';
import { ApiError } from '@/lib/api';
import { formatSandboxActionError } from './sandboxActionError';

const t = (key: string, options?: Record<string, unknown>) => {
  if (key === 'errors.closeTerminalBeforePause') return 'close terminal first';
  if (key === 'errors.conflict') return String(options?.message ?? '');
  if (key === 'errors.actionFailed') return String(options?.message ?? '');
  return key;
};

describe('formatSandboxActionError', () => {
  it('maps active terminal pause conflicts to a user-facing hint', () => {
    const err = new ApiError(
      409,
      'Other: Pause vm failed:sandbox pause forbidding, terminate exec tasks first'
    );

    expect(formatSandboxActionError(err, t)).toBe('close terminal first');
  });
});
