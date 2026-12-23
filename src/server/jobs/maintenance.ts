/** Prevent overlapping runs and finish an active run before shutdown. */
export function startMaintenance(
  operation: (run: 'startup' | 'scheduled') => Promise<void>,
  interval = 60_000
) {
  let pending: Promise<void> | undefined;
  const tick = (run: 'startup' | 'scheduled') => {
    if (pending) {
      return;
    }
    pending = operation(run)
      .catch((error) => {
        console.error('Running VPN maintenance failed:', error);
      })
      .finally(() => {
        pending = undefined;
      });
  };
  const timer = setInterval(() => tick('scheduled'), interval);
  tick('startup');
  return async () => {
    clearInterval(timer);
    await pending;
  };
}
