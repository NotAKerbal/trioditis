import { getAuthConfigProvider } from '@convex-dev/better-auth/auth-config'
import type { AuthConfig } from 'convex/server'

// Convex checks tokens against Better Auth's JWKS, fetched from this deployment's site URL, and
// against a household Core's (ADR 0016 of the v2 repository, §1): Core's Messages token key as a
// `data:` JWKS, so the backend fetches nothing for it. Convex refuses to deploy an auth config
// that references a variable that isn't set, so every install sets both Core variables
// (deploy/scripts/deploy-functions.sh): a standalone (`local`) install sets the inert issuer
// `https://core-identity-off.invalid` and a key set with no keys, which refuse every Core token.
// Convex's own check of a Core token proves too little (no `typ`, lifetime or `iat` check), so
// every call is also bound to a token coreIdentity.claim verified (lib/coreIdentity.ts).
export default {
  providers: [
    getAuthConfigProvider(),
    {
      type: 'customJwt',
      issuer: process.env.TRIODITIS_CORE_ISSUER as string,
      applicationID: 'trioditis:messages',
      algorithm: 'ES256',
      jwks: process.env.TRIODITIS_CORE_JWKS as string,
    },
  ],
} satisfies AuthConfig
