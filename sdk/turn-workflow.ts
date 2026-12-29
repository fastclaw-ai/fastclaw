// Only included by Nitro's cloudflare_module entry.
// @ts-ignore Provided by workerd, absent from the Node build.
import { WorkflowEntrypoint } from 'cloudflare:workers';
import { useNitroApp } from 'nitro/app';

type Step = {
  do<T>(
    name: string,
    options: { retries: { limit: number; delay: string }; timeout: string },
    fn: () => Promise<T>
  ): Promise<T>;
};

// Use the app's own server environment, config and per-request DB scope.
// No HTTP route is registered. A remote request cannot set these properties.
export async function invokeTurn(
  action: 'recover' | 'pull' | 'completed' | 'failed',
  id = ''
) {
  const request = Object.assign(new Request('https://turn.invalid/'), {
    turnOperation: { action, id },
  });
  const response = await useNitroApp().fetch(request);
  if (!response.ok || response.headers.get('x-turn-internal') !== '1')
    throw new Error('Internal turn operation failed');
  return response.text();
}

export class TurnRunner extends WorkflowEntrypoint {
  async run(event: { payload: { id: string } }, step: Step) {
    const { id } = event.payload;
    // The external claim is consumed once. Do not repeat business side effects
    // on an ambiguous crash. Only acknowledgement has automatic retries.
    const state = await step.do(
      'pull and settle',
      { retries: { limit: 0, delay: '1 second' }, timeout: '35 minutes' },
      () => invokeTurn('pull', id)
    );
    if (state === 'completed' || state === 'failed') {
      await step.do(
        'acknowledge',
        { retries: { limit: 6, delay: '5 seconds' }, timeout: '30 seconds' },
        () => invokeTurn(state, id)
      );
    }
  }
}
