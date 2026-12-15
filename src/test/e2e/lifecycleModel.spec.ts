import {
  checkSequence,
  earlyConflict,
  hookPhase,
  profileAddresses,
  seeds,
  sequence,
  type Driver,
} from '../helpers/lifecycleModel';

import { expect, test } from './fixtures';
import { generation, restartScenario } from './restartScenario';

const iface = '/api/admin/interface';

test.use({ keepNamespace: true, ipv6: true });

for (const scenarioSeed of [null, ...seeds.slice(0, 2)]) {
  const early = scenarioSeed === null;
  const seed = scenarioSeed ?? 12;
  const title = early
    ? 'packaged port conflict before PreDown'
    : `packaged lifecycle sequence seed=${seed} (${hookPhase(seed)})`;
  test(title, async ({ app, api, request }) => {
    test.slow();
    const scenario = await restartScenario(app, api, request);
    const saved = await api.json(iface);
    await app.shell(
      '(ip link add wg-holder type wireguard || wireguard-go wg-holder) && ip link set wg-holder up'
    );
    const release = () =>
      app.execServer(['wg', 'set', 'wg-holder', 'listen-port', '0']);

    let first = true;
    async function setup(): Promise<Driver> {
      const { client, peer } = scenario;
      if (!first) {
        await release();
        await api.post(iface, saved);
        await api.post(iface + '/cidr', {
          ipv4Cidr: saved.ipv4Cidr,
          ipv6Cidr: saved.ipv6Cidr,
        });
        await api.post(iface + '/restart');
        await api.post(client + '/enable');
        await api.post(client, {
          ...(await api.json(client)),
          ipv4Address: '10.8.0.42',
        });
        await release();
      }
      first = false;
      const occupy = 'wg set wg-holder listen-port 51901';
      const original = await scenario.arm(
        hookPhase(seed),
        early ? 'true' : occupy
      );
      if (early) {
        await app.shell(occupy);
      }
      return {
        conflict: early ? 'early' : undefined,
        original,
        key: peer.publicKey,
        ipv6: peer.ipv6Address,
        async step(action) {
          let rejected = false;
          switch (action) {
            case 'save':
              await scenario.stageNetwork();
              break;
            case 'disable':
            case 'enable':
              await api.post(client + '/' + action);
              break;
            case 'release':
              await release();
              break;
            case 'restart': {
              const reply = await request.post(iface + '/restart', {
                headers: api.headers,
              });
              rejected = !reply.ok();
              break;
            }
            case 'interrupt':
              await app.stopProcess('KILL');
              await app.startProcess();
              await expect(async () => {
                expect((await request.get('/api/health')).status()).toBe(204);
              }).toPass({ timeout: 10000 });
              break;
            default:
              throw new Error('Use the unit adapter for ' + action);
          }
          const status = await api.json(iface);
          const health = (await request.get('/api/health')).status();
          expect([204, 503]).toContain(health);
          const peers = (await app.show('allowed-ips'))
            .split('\n')
            .filter(Boolean)
            .map((line) => {
              const [key, ...allowed] = line.split(/[\s,]+/);
              return [key, ...allowed.sort()].join(' ');
            });
          return {
            ...(await scenario.allocation()),
            profile: profileAddresses(await api.download(client)),
            peers,
            port: Number(await app.show('listen-port')),
            generation: await generation(app),
            ready: health === 204,
            restartRequired: status.restartRequired,
            syncPending: !!status.syncReason,
            hookRuns: (await app.read('/tmp/runs')).split('\n').filter(Boolean)
              .length,
            rejected,
          };
        },
      };
    }
    await checkSequence(
      seed,
      early ? earlyConflict : sequence(seed, 'short'),
      setup,
      6
    );
  });
}
