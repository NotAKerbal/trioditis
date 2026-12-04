# Native Messages, phase 0 spikes (Convex side)

Throwaway spike code for Trioditis v2's ADR 0016 ("Messages becomes a native app, signed in by
Core"), phase 0. Not part of the workspace or of any build; it has its own install
(`pnpm install` here; its own `pnpm-workspace.yaml`). Results and the go/no-go are recorded in
v2's `docs/adr/0016-messages-native.md`, "Phase 0 results".

- `convex/`: a minimal deployment for the pinned self-hosted Convex (`convex-backend`
  `80befbc1…`, npm `convex` 1.50.0, as `deploy/compose/compose.yml` and the lockfile pin):
  a `customJwt` provider whose JWKS is a `data:` URI from `CORE_JWKS`, leases with versioned
  scheduled expiry, the bearer binding (`claim` verifies a token strictly and records its `tid`;
  every function finds the caller's own verified token by `tid`), and jose checks of session and
  step tokens inside mutations.
- `lib/tokens.mjs`: a minimal test issuer (ES256, the ADR's claims with `tid`, and broken variants). Keys
  live in `.state/keys.json` (0600, ignored by git) and are never printed.
- `spike1-tokens.mjs`, `spike1b-own-checks.mjs`: which tokens Convex accepts (HTTP, and the
  websocket with each callback and how it ended), what it exposes, its expiry and not-before
  leeway, and verification in Messages' own code (`claim`'s check, every step-token requirement).
- `spike3-binding.mjs`: the bearer binding, adversarially: a lease made with a valid token, then
  tokens Convex accepts but `claim` refuses, with the same `sub` and `sid`, skipping `claim`;
  every read and write must fail. Exits 1 otherwise.
- `spike2-leases.mjs refresh|lag|burst|stale`: a subscription across token refreshes (then a wait
  past every lease version's deadline and the expiry jobs' own records), lease deletion lag
  (sequential and 100 at once), and a websocket whose token is never refreshed.

The stack (project `m0spk2`, Convex admin port 3320) is v2's `spikes/messages-phase0/stack`:

    UPSTREAM=<this checkout> <v2>/spikes/messages-phase0/stack/run.sh up
    node spike1-tokens.mjs && node spike1b-own-checks.mjs && node spike3-binding.mjs
    SPIKE2_OUT=$PWD/results/spike2-lag.json node spike2-leases.mjs lag   # one mode per file
    <v2>/spikes/messages-phase0/stack/run.sh down
