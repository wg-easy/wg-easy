import {
  checkSequence,
  profileAddresses,
  scenarios,
  sequence,
  type Driver,
} from '../helpers/lifecycleModel';

import { expect, test } from './fixtures';
import {
  gateways,
  generation,
  releasePort,
  restartScenario,
  startPortHolder,
} from './restartScenario';

const iface = '/api/admin/interface';

test.use({ keepNamespace: true, ipv6: true });

for (const model of scenarios('short')) {
  const { phase, seed, resource } = model;
  const gateway = resource === 'gateway';
  const title = `packaged lifecycle sequence seed=${seed} ${resource} ${phase}`;
  test(title, async ({ app, api, request }) => {
    test.slow();
    if (gateway) {
      await api.post(iface, {
        ...(await api.json(iface)),
        routingTable: '600',
      });
    } else {
      await startPortHolder(app);
    }
    const scenario = await restartScenario(app, api, request);
    const saved = await api.json(iface);
    const occupy = gateway
      ? 'ip -4 route add default dev lo table 600'
      : 'wg set wg-holder listen-port 51901';
    const release = () =>
      gateway
        ? app.shell('ip -4 route del default dev lo table 600')
        : app.shell(releasePort);
    const defaults = async () =>
      (await app.shell('ip -4 route show table all exact default'))
        .split('\n')
        .filter((route) => /\btable 600\b/.test(route));
    // A reduced replay can end before the armed hook runs. Resetting the
    // original network can then run that hook for the first time.
    async function resetConflict() {
      if (
        !gateway ||
        (await defaults()).some((route) => /\bdev lo\b/.test(route))
      ) {
        await release();
      }
    }

    let first = true;
    async function setup(): Promise<Driver> {
      const { client, peer } = scenario;
      if (!first) {
        await resetConflict();
        if (gateway) {
          await api.post(client, {
            ...(await api.json(client)),
            serverAllowedIps: [],
          });
        }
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
        await resetConflict();
      }
      first = false;
      const original = await scenario.arm(
        phase === 'early' ? 'preDown' : phase,
        phase === 'early' ? 'true' : occupy
      );
      if (phase === 'early') {
        await app.shell(occupy);
      }
      return {
        conflict: phase,
        resource,
        original,
        key: peer.publicKey,
        ipv6: peer.ipv6Address,
        async step(action) {
          let rejected = false;
          switch (action) {
            case 'save':
              await scenario.stageNetwork();
              if (gateway) {
                await scenario.editClient({
                  ...(await api.json(client)),
                  serverAllowedIps: ['0.0.0.0/0'],
                });
              }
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
          const routes = gateway ? await defaults() : [];
          expect(routes.length).toBeLessThanOrEqual(1);
          if (routes.length) {
            expect(routes[0]).toMatch(/\bdev (?:lo|wg0)\b/);
          }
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
            defaultTable: routes.some((route) => /\bdev wg0\b/.test(route))
              ? 600
              : null,
            operatorTable: routes.some((route) => /\bdev lo\b/.test(route))
              ? 600
              : null,
            port: Number(await app.show('listen-port')),
            generation: await generation(app),
            gateways: await gateways(app),
            ready: health === 204,
            restartRequired: status.restartRequired,
            syncPending: status.syncPending || !!status.syncReason,
            hookRuns: (await app.read('/tmp/runs')).split('\n').filter(Boolean)
              .length,
            rejected,
          };
        },
      };
    }
    await checkSequence(seed, sequence(model, 'short'), setup, 6);
  });
}
