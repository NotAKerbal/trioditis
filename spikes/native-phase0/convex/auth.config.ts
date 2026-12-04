import type { AuthConfig } from 'convex/server'

// ADR 0016 §1 "Messages trusts Core": one customJwt provider, issuer and audience exact, ES256,
// and the JWKS as a data: URI from a required deployment variable, so the backend fetches
// nothing over the network. Phase 0 spike: CORE_ISSUER and CORE_JWKS are set by run.sh.
export default {
  providers: [
    {
      type: 'customJwt',
      issuer: process.env.CORE_ISSUER as string,
      applicationID: 'trioditis:messages',
      algorithm: 'ES256',
      jwks: process.env.CORE_JWKS as string,
    },
  ],
} satisfies AuthConfig
