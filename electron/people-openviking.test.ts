import http from 'http';
import fs from 'fs';
import path from 'path';
import { afterEach, describe, expect, it } from 'vitest';
import { OV_PEOPLE_FORWARD_HEADER, forwardOpenVikingPeopleToGo, openVikingPeopleNodeGuard } from './people-openviking';

describe('OpenViking Node people route guards', () => {
    const servers: http.Server[] = [];
    afterEach(async () => {
        while (servers.length) {
            const s = servers.pop()!;
            await new Promise<void>(r => s.close(() => r()));
        }
    });

    it('builtin path stays local and OV path forwards once without loops', () => {
        expect(openVikingPeopleNodeGuard(false, false)).toBe('builtin');
        expect(openVikingPeopleNodeGuard(false, true)).toBe('builtin');
        expect(openVikingPeopleNodeGuard(true, false)).toBe('forward');
        expect(openVikingPeopleNodeGuard(true, true)).toBe('refuse');
    });

    it('forwardOpenVikingPeopleToGo sends body and loop guard header to target server', async () => {
        const seen: Array<{ method: string; url: string; body: string; header: string }> = [];
        const srv = http.createServer((req, res) => {
            const chunks: Buffer[] = [];
            req.on('data', c => chunks.push(c));
            req.on('end', () => {
                seen.push({
                    method: req.method || '',
                    url: req.url || '',
                    body: Buffer.concat(chunks).toString('utf8'),
                    header: String(req.headers[OV_PEOPLE_FORWARD_HEADER] || ''),
                });
                res.setHeader('Content-Type', 'application/json');
                res.statusCode = 200;
                res.end(JSON.stringify({ ok: true }));
            });
        });
        servers.push(srv);
        await new Promise<void>(r => srv.listen(0, '127.0.0.1', () => r()));
        const addr = srv.address();
        if (!addr || typeof addr === 'string') throw new Error('no addr');
        const out = await forwardOpenVikingPeopleToGo({
            goBaseUrl: `http://127.0.0.1:${addr.port}`,
            path: '/api/people/bob/append?botId=b1',
            method: 'POST',
            body: { text: 'hello' },
        });
        expect(out.status).toBe(200);
        expect(out.body).toEqual({ ok: true });
        expect(seen).toHaveLength(1);
        expect(seen[0].header).toBe('1');
        expect(JSON.parse(seen[0].body)).toEqual({ text: 'hello' });
    });

    it('server.ts people handlers call guard before touching local .md files across full method bodies', () => {
        const src = fs.readFileSync(path.join(__dirname, 'server.ts'), 'utf8');
        const sliceMethod = (sig: string): string => {
            const start = src.indexOf(sig);
            expect(start).toBeGreaterThan(0);
            const rest = src.slice(start);
            const nextRel = rest.slice(1).search(/\n {4}private /);
            expect(nextRel).toBeGreaterThan(0);
            return rest.slice(0, nextRel + 1);
        };
        const checkOrder = (body: string): void => {
            const guardIdx = body.indexOf('openVikingPeopleNodeGuard');
            expect(guardIdx).toBeGreaterThan(0);
            expect(guardIdx).toBeLessThan(body.length);
            for (const token of ['writeFileSync', 'unlinkSync']) {
                const idx = body.indexOf(token);
                expect(idx === -1 || guardIdx < idx).toBe(true);
            }
        };
        for (const sig of ['private async getPeople(', 'private async getPerson(', 'private async putPerson(', 'private async deletePerson(']) {
            const body = sliceMethod(sig);
            expect(body.length).toBeGreaterThan(100);
            checkOrder(body);
        }
        const guarded = sliceMethod('private async putPerson(');
        const broken = guarded.replace('openVikingPeopleNodeGuard', 'removedGuard');
        expect(broken.indexOf('openVikingPeopleNodeGuard')).toBe(-1);
        expect(() => checkOrder(broken)).toThrow();
    });
});
