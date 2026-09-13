# Changes

## 0.9.0

### Canvas edits

- Agents add, remove and connect nodes on the open canvas: `graph.edit` takes `add_node`, `remove_node`, `connect` and `disconnect`, and its answer lists the ids of added nodes as `added` (GRAPH.md).

### ComfyUI's page in OpenAbstractions

- ComfyUI's page and its Setup card show the integration's state and the ComfyUI copies on this computer from ComfyUI's own declarations: the connector's image carries a Panel manifest (`OA_PANEL_MANIFEST`), and the helper publishes the contexts `integration` and `hosts` with the commands `host.connect`, `host.use`, `host.add` and `integration.undo`. Connecting a ComfyUI copy OpenAbstractions did not build, and undoing an update, are the person's own clicks.
- After a direct MSI install or major upgrade commits, the installer runs `comfyui-connector install-finish` to connect the chosen ComfyUI, request native registration and write the Start menu shortcut. Use Setup to remove an earlier OpenAbstractions build of ComfyUI.
- ComfyUI asks for its own picture setup: once the person keeps the connector, it sends the installer's request through applications@3 `RequestSetup("image")`, and OpenAbstractions asks one setup question naming ComfyUI. Setup's Finish no longer asks about ComfyUI.

### Model folders

- The adapter publishes the folders ComfyUI reads model files from as entities of the App Model kind `model_folders` in its `model_folders` context, one `{"path": "<absolute folder>"}` each: ComfyUI's models tree and every folder its own `folder_paths` registers, `extra_model_paths.yaml` folders included. The node pack serves them to the adapter at `/openabstractions/model_folders`. OA keeps its own model files in these folders, and no longer reads ComfyUI's `extra_model_paths.yaml`, `extra_models_config.yaml` or `listening.json` for this.

### Desktop backend download

- The AMD backend download follows its OA job with FollowWork: each change of state or progress answers at once, and a read with no change waits up to 30 s.

### Logging

- The ComfyUI server OA starts for a Comfy Desktop install writes its output to OA logging as records of the comfyui application, one per line, with `output.stream`, `output.program` and `output.launch`. The connector's `output-relay` holds the output pipes beside the server and outlives the connector. `server.log` is no longer written; read the lines with `openabstractions logs --app comfyui`.

## 0.8.0

### Application identity, Connect and native relay

- ComfyUI registers itself through a native self-only registration front door.
- OA grants ComfyUI's rules to the program it records for ComfyUI's calls.
- The native relay keeps cancellation working for every operation.
- The relay finds the IPC library through the shared recorded discovery.
- Permission guidance requires a configured relay program.
- The portable ComfyUI manifest and the pre-0.8.0 application route are retired.
- ComfyUI's Python logging reaches OA's logging service through the connector, with credentials redacted and noisy loggers held back. ComfyUI logs as usual when OA is away.

### Card leases

- ComfyUI joins OA's resource management as a lease holder: the connector leases card:0 for each model ComfyUI loads, and OA frees an idle ComfyUI model, between prompts, when one of its own engines needs the memory. A running prompt is never cut short. ComfyUI loads as before when OA cannot answer.

### Desktop installer, backend launch and pinned inputs

- The custom ComfyUI Desktop build acquires its backend through an Electron-owned bridge.
- The backend comes from pinned, verified inputs with a sealed Python home.
- The launcher keeps working with long Windows paths.
- macOS builds stage an app-local CPython host with its native dependencies.
- An unsigned local native ComfyUI preview can be built for testing.

### Graph presentation and app model

- The app model shares one native Facade core across languages.
- `?oa_recipe=picture` requires a one-time token.
- The loopback address and client are shared, and arrival tokens are capped.
- ComfyUI video jobs stay visible and controllable after an app restart.
- The ComfyUI helper prints the same waiting sentence as other OA clients.
- Comfy Desktop's own window carries the graph context, admitted like ComfyUI Desktop's.
- Setup finds Comfy Desktop's installed ComfyUIs through its installations.json.
- Agents read, edit and run the open canvas: `graph.read`, `graph.choices`, `graph.edit` and `graph.run` replace `node.set_widget` (GRAPH.md).
- A run's outputs reach the person's Pictures, Videos or Music folder under OpenAbstractions, and `job.status` answers each with its digest, size, media type and path.

### Downloads and storage reuse

- The ComfyUI node no longer falls back to the Manager downloader.
- The legacy provider and the resident prototype are removed.
- Content writes flush the drive cache, with `F_FULLFSYNC` on macOS.
- Model preparation stays generic, and ComfyUI's choices bind to its native caller.
- Workflows load with the model files OA keeps in its local store when this ComfyUI loads them, within the same model family and role; other files stay as the template names them (MODEL-AND-ENGINE.md, Step 1).
