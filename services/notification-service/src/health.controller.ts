import { Controller, Get } from '@nestjs/common';

import { RealtimeGateway } from './realtime/realtime.gateway';

@Controller()
export class HealthController {
  constructor(private readonly realtime: RealtimeGateway) {}

  @Get('healthz')
  live() {
    return { status: 'ok' };
  }

  /**
   * Readiness reports the connected-socket count so a drain can be observed:
   * during a rolling update this pod should be losing sockets, not gaining
   * them, and a count that keeps climbing means the LB is still sending it
   * upgrade requests.
   */
  @Get('readyz')
  ready() {
    return { status: 'ready', connections: this.realtime.connectedCount() };
  }
}
