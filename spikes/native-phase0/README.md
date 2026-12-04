# Native Messages, phase 0 spikes (Convex side)

Throwaway spike code for Trioditis v2's ADR 0016 ("Messages becomes a native app, signed in by
Core"), phase 0. Not part of the workspace or of any build; it has its own install
(`pnpm install` here; its own `pnpm-workspace.yaml`). Results and the go/no-go are recorded in
v2's `docs/adr/0016-messages-native.md`, "Phase 0 results".

- `convex/`: a minimal deployment for the pinned self-hosted Convex (`convex-backend`
  `80befbc1…`, npm `convex` 1.50.0, as `deploy/compose/compose.yml` and the lockfile pin):
  a `customJwt` provider whose JWKS is a `data:` URI from `CORE_JWKS`, leases with versioned
  scheduled expiry, and jose checks of session and step tokens inside mutations.
- `lib/tokens.mjs`: a minimal test issuer (ES256, the ADR's claims, and broken variants). Keys
  live in `.state/keys.json` (0600, ignored by git) and are never printed.
- `spike1-tokens.mjs`, `spike1b-own-checks.mjs`: which tokens Convex accepts, what it exposes,
  its expiry and not-before leeway, and verification in Messages' own code.
- `spike2-leases.mjs refresh|lag|burst|stale`: a subscription across token refreshes, lease
  deletion lag (sequential and 100 at once), and a websocket whose token is never refreshed.

The stack (project `m0spk`, Convex admin port 3320) is v2's `spikes/messages-phase0/stack`:

    UPSTREAM=<this checkout> <v2>/spikes/messages-phase0/stack/run.sh up
    node spike1-tokens.mjs && node spike1b-own-checks.mjs
    SPIKE2_OUT=$PWD/results/spike2-lag.json node spike2-leases.mjs lag   # one mode per file
    <v2>/spikes/messages-phase0/stack/run.sh down
