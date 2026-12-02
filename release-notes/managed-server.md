New: A server can run behind another Trioditis server that manages it, with its own sign-in, accounts and data (Self-hosting, Managed by another server).
Security: Only the Convex paths the apps use are served under /convex; its admin and deploy API answers 404.
Security: No other site can show the app in a frame, unless the server allows it with --frame-ancestors.
New: Shown in another site's frame, the app opens its own page to add a passkey or turn on notifications, and offers it when a passkey doesn't work there.
Internal: New commands for a managed server: deploy/trioditis hold, start-bridges, update --to and jwks-check; install.sh --prepare-only, --edge-network and --images-from.
Internal: install.sh --prepare-only --no-runtime prepares the settings and keeps the running server's deploy/runtime as it is.
New: deploy/trioditis restore can restore into another project (--project), hold the bridges (--hold-bridges) and pass install options after --.
New: deploy/trioditis fence keeps a server off everything but its proxy while a copy of it starts elsewhere (fence --check, fence --remove).
