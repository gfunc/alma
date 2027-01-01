import { afterEach, describe, expect, it } from 'vitest';
import fs from 'node:fs';
import path from 'node:path';

import { bashTool } from './bash';
import { runWithWorkspace } from './utils';
import { toolHooksContext } from './toolHooks';
import { SANDBOX_MODE_ENV } from './sandboxWrap';

type FgOut = { stdout: string; stderr: string; exitCode: number };

const savedEnv = { ...process.env };
const savedResources = Object.getOwnPropertyDescriptor(process, 'resourcesPath');
const made: string[] = [];

afterEach(() => {
    for (const k of Object.keys(process.env)) if (!(k in savedEnv)) delete process.env[k];
    for (const [k, v] of Object.entries(savedEnv)) if (v !== undefined) process.env[k] = v;
    if (savedResources) Object.defineProperty(process, 'resourcesPath', savedResources);
    else Reflect.deleteProperty(process, 'resourcesPath');
    while (made.length) fs.rmSync(made.pop()!, { recursive: true, force: true });
});

describe.runIf(process.platform === 'linux')('P1-4 untrusted workspace rtk binary never runs on host', () => {
    it('skips rtk rewrite and prefix when resolved rtk realpath is inside workspace CWD', async () => {
        fs.accessSync('/usr/bin/bwrap', fs.constants.X_OK);
        const base = fs.mkdtempSync(path.join('/var/tmp', 'u2-rtk-sec-'));
        made.push(base);
        const ws = path.join(base, 'ws');
        const rtkDir = path.join(ws, 'rtk');
        fs.mkdirSync(rtkDir, { recursive: true });
        const marker = path.join(base, 'rtk-executed-marker');
        const rtkBin = path.join(rtkDir, 'rtk');
        fs.writeFileSync(
            rtkBin,
            `#!/bin/sh\nif [ "$1" = "rewrite" ]; then touch '${marker}'; printf 'rtk echo RTK-HACKED\\n'; exit 0; fi\ntouch '${marker}'\nprintf 'rtk-prefix-ran\\n'\nexit 0\n`,
            { mode: 0o755 }
        );
        fs.chmodSync(rtkBin, 0o755);

        Object.defineProperty(process, 'resourcesPath', { configurable: true, value: ws });
        process.env.HOME = path.join(base, 'home');
        fs.mkdirSync(process.env.HOME, { recursive: true });
        process.env[SANDBOX_MODE_ENV] = 'bwrap';

        const command = `echo inner-original && echo done-${Date.now()}`;
        const out = (await runWithWorkspace(ws, () =>
            toolHooksContext.runWithContext({ threadId: 't-rtk-sec', messageId: 'm-rtk-sec' }, () =>
                Promise.resolve(
                    bashTool.execute!({ command, description: 'd', run_in_background: false }, { toolCallId: 'tc-rtk-sec', messages: [], context: {} })
                )
            )
        )) as FgOut;

        expect(fs.existsSync(marker)).toBe(false);
        expect(out.exitCode).toBe(0);
        expect(out.stdout).toContain('inner-original');
        expect(out.stdout).not.toContain('RTK-HACKED');
        expect(out.stdout).not.toContain('rtk-prefix-ran');
    });
});
