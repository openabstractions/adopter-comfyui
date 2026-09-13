# MCP Apps host preparation evidence

Observed 2026-09-19 on Windows in isolated worktree and ignored `.forks` state.

## Primary reference

- Official Apps SDK/reference host: `modelcontextprotocol/ext-apps` tag `v2.0.0`,
  commit `352f6ced4d80772e92b4e7a311854481a8d65b04`.
- Stable Apps specification: `2026-01-26`, extension
  `io.modelcontextprotocol/ui`, resource MIME type
  `text/html;profile=mcp-app`.
- The official testing guide identifies `examples/basic-host` as the local
  reference implementation. It uses a separate-origin outer sandbox iframe and
  an inner `srcdoc` iframe.

Sources:

- <https://github.com/modelcontextprotocol/ext-apps/blob/v2.0.0/docs/testing-mcp-apps.md>
- <https://github.com/modelcontextprotocol/ext-apps/blob/v2.0.0/examples/basic-host/README.md>
- <https://github.com/modelcontextprotocol/ext-apps/blob/v2.0.0/specification/2026-01-26/apps.mdx>

## Checks performed

```text
npm run build
PASS: TypeScript check and single-file App build; dist/app.html 210.87 kB.

npm test
PASS: exact ordinary CallToolResult identity retained; missing/oversized
structured proposal refused; non-loopback and path-bearing host origins refused;
mismatched present Origin refused; token reads, request concurrency and
negotiation history bounded; malformed proposed results refused while typed
refusal records remain unchanged.

npm run --workspace examples/basic-host build
PASS after the recorded two-file patch.

npm run test:reference-host
PASS: negotiated io.modelcontextprotocol/ui with
text/html;profile=mcp-app, called comfy_read_context through the same adapter,
and rendered Node 70 / steps / 8 -> 12 / fixture-proposal inside the official
host's inner App view.
```

The captured comparison is
[reference-host-render.png](evidence/reference-host-render.png). The isolated
user-facing card is [proposal-card.png](evidence/proposal-card.png). The measured
tool-call-to-card-render interval was 179.6 ms and the official host's result
panel settled by 354.9 ms in this local deterministic run. The final screenshot
contains the settled Tool Result panel; the earlier `Loading result...` image
was an early capture rather than a persistent host failure. The canonical
proposal record was 192 bytes, the complete model-visible `CallToolResult` JSON
was 478 bytes, and the bundled App resource was 210,407 bytes. These are
observed component values from one run, not thresholds.

The runtime adapter is three files (`server.mjs`, `app.html`, `src/app.ts`), 350
lines and 15,359 source bytes. The pinned host compatibility patch is two files
and a 30-line unified diff. Build configuration, lockfile, tests and evidence
are excluded from that adapter-source count.

The unmodified reference host sent initialize without
`capabilities.extensions.io.modelcontextprotocol/ui`; the adapter recorded
`negotiated:false`. After applying the explicit capability patch, the adapter
recorded `negotiated:true` with MIME type `text/html;profile=mcp-app`.

A deterministic ordinary-server fixture proved that the patched host listed
the UI-associated tool, loaded its `ui://` resource, completed the App
handshake and rendered the exact proposal fields in a headless system Edge.
The focused identity assertion also proves that the ordinary server's exact
`CallToolResult` object is the object returned by the Apps adapter.
The check started the ordinary child, adapter, host, sandbox and browser in one
foreground process and closed every component in `finally`. It used no ComfyUI
process, credential file, private workflow or user setting.

The current preview input and output carry `instance`, `context` and `revision`
unchanged. The deterministic check asserts all three in the rendered card. The
adapter exposes the ordinary server's read-only `comfy_read_context` tool on the
same connection, then passes all three input values through without inference or
replacement. The primary card keeps opaque values and any fixture proposal token
inside collapsed Technical details.

An optional bounded `application_instance` returned by the OA-backed ordinary
server is preserved in context and preview calls and appears only in Technical
details. The deterministic non-OA fixture omits it. No Apps view asserts or
synthesizes that handle.

The adapter rejects an HTTP request carrying an Origin other than its configured
exact loopback host Origin before MCP handling. Requests without an Origin are
accepted for the reference host's server-side proxy and native MCP clients.
This fixture policy treats those local callers as trusted and supplies no OA
caller authorization. HTTP JSON bodies and returned tool records are limited to
16 KiB, with at most four active requests. Credential reads use a fixed
4,097-byte buffer and refuse files larger than 4,096 bytes. The adapter retains
the latest 64 initialize negotiation events. Setup failures after stdio
connection close the ordinary child, and listen failures also close the HTTP
server.

## Human clarity observation

The first human check failed. Asked which node and parameter would change and
whether it had happened, the response was only `KSample fixture`. Follow-up
feedback was: `Call Tool button made little sense ... had to pull myself
together to understand slightly context` and `if user sees this message out of
context then wtf why am I seeingthis`. This identifies missing task/proposal
context as well as weak labels. The revised deterministic card now says
`Preview — nothing changed yet` and asks `Change KSampler node 70's steps from
8 to 12?`; it also labels the fixture demonstration. No repeated human quiz was
run, so the revised card has no human-success claim. The full reference-host
screenshot retains the developer `Call Tool` chrome that contributed to the
failed check.

Automatic approval review rejected the credential-backed local-server launches with the sole result
`blocked by policy`; it provided no further reason. A fresh
credential-file-only retry after explicit user approval received the same
rejection before process start. The credential-backed live ComfyUI render was
not run, and no live-state or human-comprehension claim is recorded.

The earlier official-repository `npm ci` placed `bun@1.3.10` at
`.forks/ext-apps-v2.0.0/node_modules/bun` for upstream build scripts. It was not
installed globally. The host server was later run with Node 24.19 using
`--experimental-strip-types`. All host and adapter processes started for this
check were stopped.

This artifact does not complete D1. It supplies a runnable, version-pinned
comparison path and exposes a reference-host negotiation defect. A future
controlled run still needs a rendered live record from the ComfyUI state owner,
the person-observation form, latency/context byte measurements and the existing
OA composition criteria.
