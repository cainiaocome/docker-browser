# TODO

## Evaluate Selkies as an optional viewer backend

Status: idea (not implemented)

References:
- https://github.com/selkies-project/selkies
- https://docs.selkies.io/
- https://docs.selkies.io/latest/components/base-image/
- https://docs.selkies.io/latest/usage/

### Goal

Improve the human-facing live preview compared with noVNC. Selkies offers a more
modern HTML5 client with scaling/fit, fullscreen, touch and trackpad gestures,
two-way clipboard, audio, file transfers, printing, quality controls, and optional
dynamic resolution. Its default WebSockets transport can run through the existing
HTTP/WebSocket proxy without STUN/TURN or UDP.

### Proposed approach

- Add an optional viewer setting, for example
  `BROWSER_VIEWER=novnc|selkies`, defaulting to `novnc` until Selkies has been
  benchmarked and proven stable.
- Keep `Xvfb`, Openbox, tint2, Chromium flags, dark mode, extension policy,
  and CDP behavior unchanged. Run `selkies` against the existing `DISPLAY=:99`
  instead of replacing the desktop with a Selkies image/desktop.
- Reverse-proxy Selkies's HTML client and `/api/websockets` endpoint through the
  controller's authenticated sandbox-session route. Keep the Selkies port
  private; do not publish it on the host.
- Disable dynamic resolution and lock the display to the sandbox's configured
  width/height (default 1920x1080) so CDP automation and API dimensions remain
  deterministic.
- Initially disable unneeded server features (audio, printing, file transfers,
  computer-use endpoints) to limit image size and attack surface.
- Keep noVNC available as a fallback.

### Things to verify before adopting it

- Packaging compatibility with the current Debian runtime base and resulting
  image-size/startup-time impact.
- CPU-only performance and bandwidth at 1920x1080, plus text sharpness during
  scrolling and animated content.
- Behavior over plain HTTP: WebCodecs and clipboard APIs may require a secure
  context (HTTPS or localhost); JPEG fallback may be heavier.
- Complete authentication/proxy coverage for all Selkies HTTP and WebSocket
  endpoints.
- License obligations: Selkies is MPL-2.0 and its encoding stack may include
  GPL components depending on the build; review notices and source-distribution
  requirements before publishing an image bundled with it.
- End-to-end tests through the controller proxy for view loading, input,
  clipboard, resize behavior, and fallback to noVNC.
