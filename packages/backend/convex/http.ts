import { httpActionGeneric, httpRouter, type HttpRouter, type PublicHttpAction } from 'convex/server'
import { authComponent, createAuth } from './auth'
import { identityMode } from './lib/coreIdentity'
import { mcp } from './mcp'

const http = httpRouter()

authComponent.registerRoutes(http, createAuth)

type Handler = (ctx: unknown, request: Request) => Promise<Response>

/**
 * /mcp, its OAuth endpoints under /mcp/oauth, and the OAuth discovery documents at /.well-known.
 * In core mode (ADR 0016 of the v2 repository, decision 11) each answers 404, decided at every
 * request from the deployment's settings, so a deployment that moves to core mode serves none of
 * them from then on, with no redeploy of its own.
 */
mcp.registerRoutes({
  route: (spec: Parameters<HttpRouter['route']>[0]) => {
    const inner = (spec.handler as unknown as { _handler: Handler })._handler
    http.route({
      ...spec,
      handler: httpActionGeneric(async (ctx, request) =>
        identityMode() === 'core' ? new Response(null, { status: 404 }) : await inner(ctx, request),
      ) as PublicHttpAction,
    } as Parameters<HttpRouter['route']>[0])
  },
} as HttpRouter)

export default http
