"""This ComfyUI's report to its OpenAbstractions connector, and OA's picture models.

report() writes, once ComfyUI's server listens (PromptServer.start_multi_address
returned),

    %LOCALAPPDATA%\\OpenAbstractions\\ComfyUI\\listening.json
    {"pid": <this process>, "port": <its port>, "base": <this ComfyUI's folder>,
     "output": <its output folder>}

The connector (comfyui-connector.exe beside this file) serves this ComfyUI to
agents when the process holding that port's listener is the reported one and
the reported folder is its own. The report is removed when ComfyUI exits.

add_model_folders() gives ComfyUI the picture-model folders OpenAbstractions
Setup prepared: Setup names them in model-paths.json in the same folder, as
one oa-models group of diffusion_models, text_encoders and vae folders
(Setup's model paths). Each folder is added to
ComfyUI's own search paths with folder_paths.add_model_folder_path; no file of
ComfyUI or of the person is written.

Standard library only; ComfyUI's own modules are imported when called; the report goes through the
pack's pinned atomic-file owner (oa_interpreter._atomic_file_owner).
"""

import atexit
import json
import logging
import os
import socket
import threading

LOG = logging.getLogger("openabstractions")
HERE = os.path.dirname(os.path.abspath(__file__))
REPORT_NAME = "listening.json"
MODEL_PATHS_NAME = "model-paths.json"
MODEL_GROUP = "oa-models"
MODEL_CATEGORIES = ("diffusion_models", "text_encoders", "vae")
MODEL_PATHS_LIMIT = 64 * 1024


def oa_folder(environ=None):
    """%LOCALAPPDATA%\\OpenAbstractions\\ComfyUI, or None without LOCALAPPDATA."""
    local = (os.environ if environ is None else environ).get("LOCALAPPDATA")
    if not local or not os.path.isabs(local):
        return None
    return os.path.join(local, "OpenAbstractions", "ComfyUI")


def comfy_base(here=HERE):
    """This ComfyUI's folder: the one whose custom_nodes holds this pack."""
    return os.path.dirname(os.path.dirname(os.path.realpath(here)))


def listening_port(server, args=None):
    """The port ComfyUI's PromptServer listens on, or None while it does not
    listen. PromptServer sets its port once its first site listens; the
    command line's port is the fallback for a server that keeps none."""
    port = getattr(server, "port", None)
    if type(port) is not int and args is not None:
        port = getattr(args, "port", None)
    if type(port) is not int or not 0 < port < 65536:
        return None
    try:
        with socket.create_connection(("127.0.0.1", port), timeout=1):
            return port
    except OSError:
        return None


def _atomic_change():
    """The pack's pinned atomic-file owner's change(path, edit)."""
    if __package__:
        from . import oa_interpreter
    else:
        import importlib.util
        spec = importlib.util.spec_from_file_location("oa_listening_interpreter", os.path.join(HERE, "oa_interpreter.py"))
        oa_interpreter = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(oa_interpreter)
    return oa_interpreter._atomic_file_owner().change


def write_report(folder, port, base, output, pid=None, change=None):
    """Write the report whole through the atomic-file owner; returns its path."""
    os.makedirs(folder, exist_ok=True)
    path = os.path.join(folder, REPORT_NAME)
    raw = json.dumps({"pid": os.getpid() if pid is None else pid, "port": port, "base": base,
                      "output": output or ""}).encode("utf-8") + b"\n"
    (change or _atomic_change())(path, lambda previous: raw)
    return path


def remove_report(path, pid=None):
    """Remove the report when it is still this process's."""
    try:
        with open(path, "rb") as stream:
            current = json.loads(stream.read(MODEL_PATHS_LIMIT))
        if isinstance(current, dict) and current.get("pid") == (os.getpid() if pid is None else pid):
            os.remove(path)
    except (OSError, ValueError):
        pass


def _output_directory():
    try:
        import folder_paths
        return os.path.realpath(folder_paths.get_output_directory())
    except Exception:  # an older ComfyUI keeps no output folder accessor
        return ""


def _server():
    import sys
    server = sys.modules.get("server")
    return getattr(getattr(server, "PromptServer", None), "instance", None)


def _args():
    try:
        from comfy.cli_args import args
        return args
    except Exception:
        return None


def queue_changes(server, callback):
    """Call callback after each change of ComfyUI's prompt queue. PromptQueue
    calls PromptServer.queue_updated under its mutex on every put, take and
    task end, so callback only schedules work. False when this ComfyUI has
    no queue_updated."""
    hooks = getattr(server, "_openabstractions_queue_hooks", None)
    if hooks is None:
        original = getattr(server, "queue_updated", None)
        if not callable(original):
            return False
        hooks = []

        def queue_updated(*args, **kwargs):
            result = original(*args, **kwargs)
            for hook in list(hooks):
                try:
                    hook()
                except Exception as error:  # a hook never breaks ComfyUI's queue
                    LOG.warning("[openabstractions] a queue change was not followed: %r", error)
            return result
        server.queue_updated = queue_updated
        server._openabstractions_queue_hooks = hooks
    hooks.append(callback)
    return True


def queue_empty(server):
    """Whether ComfyUI runs and holds no prompt; True when it keeps no queue."""
    queue = getattr(server, "prompt_queue", None)
    remaining = getattr(queue, "get_tasks_remaining", None)
    if remaining is None:
        return True
    try:
        return remaining() == 0
    except Exception:
        return False


class AgentStop:
    """Cooperative stop on PromptServer's loop for a server OpenAbstractions
    started. A requested stop drains on each change of ComfyUI's prompt queue.

    Its forms: "agent", an agent's backend.stop; "person", the person's Stop
    in OA's Panel; "takeover", Comfy Desktop running this install now. An
    agent's and the person's stop carry this launch's key. The takeover
    carries none: a later connector that verified this process against OA's
    start record sends it too. An agent's stop is refused while the person
    uses ComfyUI, and it lapses when they start using it or its channel ends.
    The person's stop and the takeover hold until the queue is empty."""

    FORMS = ("agent", "person", "takeover")

    def __init__(self, server, key, exit=os._exit):
        self.server = server
        self.key = key
        self.exit = exit
        self.pending = None
        self.checks = None
        self.hooked = False
        # held is the form of a pending stop that holds: "person" or "takeover".
        self.held = ""

    def request(self, key, bridge_live, person_page, form="agent"):
        import hmac
        if form not in self.FORMS or not self.key or not bridge_live() or not self.ready():
            return "unavailable"
        if form != "takeover" and (not isinstance(key, str) or not key.isascii()
                                   or not hmac.compare_digest(key, self.key)):
            return "unavailable"
        if form == "agent" and self.in_use(person_page):
            return "person_using"
        if self.pending is None or not self.held and not self.pending():
            self.pending, self.checks = bridge_live, (bridge_live, person_page)
        if form != "agent" and not self.held:
            self.held = form
        if not self.hooked:
            self.hooked = queue_changes(self.server, lambda: self.server.loop.call_soon_threadsafe(self.changed))
        self.server.loop.call_soon_threadsafe(self.changed)
        return "requested"

    def changed(self):
        """The queue changed: a pending stop drains once it is empty."""
        if self.pending is not None and self.checks is not None:
            self.drain(*self.checks)

    def ready(self):
        queue = getattr(self.server, "prompt_queue", None)
        return (isinstance(getattr(self.server, "sockets", None), dict)
                and callable(getattr(self.server, "queue_updated", None))
                and hasattr(getattr(queue, "mutex", None), "__enter__")
                and callable(getattr(queue, "get_tasks_remaining", None)))

    def in_use(self, person_page):
        return bool(self.server.sockets) or person_page()

    def drain(self, bridge_live, person_page):
        if self.pending is not bridge_live:
            return
        if not self.ready() or not self.held and (not bridge_live() or self.in_use(person_page)):
            self.pending, self.held = None, ""
            return
        queue = self.server.prompt_queue
        with queue.mutex:
            if queue_empty(self.server):
                LOG.info("[openabstractions] ComfyUI stops after draining the queue for %s", {
                    "person": "the person's Stop", "takeover": "Comfy Desktop"}.get(self.held, "its starter"))
                self.exit(0)
                self.pending, self.held = None, ""


_started = False


def report(environ=None, server=None, change=None):
    """Write the report once ComfyUI listens: at once when its server already
    listens, else when PromptServer.start_multi_address returns. Returns False
    when there is nowhere to write it or this ComfyUI never says it listens."""
    global _started
    folder = oa_folder(environ)
    if folder is None or _started:
        return False
    instance = server or _server()

    def announce():
        port = listening_port(instance, _args())
        if port is None:
            LOG.warning("[openabstractions] ComfyUI's server said it listens, but its port does not answer")
            return
        try:
            path = write_report(folder, port, comfy_base(), _output_directory(), change=change)
        except Exception as error:  # the extension never stops ComfyUI from starting
            LOG.warning("[openabstractions] ComfyUI could not report its port to OpenAbstractions: %s", error)
            return
        atexit.register(remove_report, path)
        LOG.info("[openabstractions] ComfyUI listens on 127.0.0.1:%d for OpenAbstractions", port)

    def started():
        threading.Thread(target=announce, name="openabstractions-listening", daemon=True).start()

    if listening_port(instance, _args()) is not None:
        _started = True
        started()
        return True
    original = getattr(instance, "start_multi_address", None)
    if original is None:
        LOG.warning("[openabstractions] this ComfyUI does not say when its server listens; OpenAbstractions cannot attach to it")
        return False
    _started = True

    async def start_multi_address(*args, **kwargs):
        result = await original(*args, **kwargs)
        started()
        return result
    instance.start_multi_address = start_multi_address
    return True


def model_folders(folder):
    """{category: folder} of Setup's oa-models group, only existing absolute
    folders of the three known categories."""
    if folder is None:
        return {}
    try:
        with open(os.path.join(folder, MODEL_PATHS_NAME), "rb") as stream:
            raw = stream.read(MODEL_PATHS_LIMIT + 1)
        if len(raw) > MODEL_PATHS_LIMIT:
            return {}
        group = json.loads(raw).get(MODEL_GROUP)
    except (OSError, ValueError, AttributeError):
        return {}
    if not isinstance(group, dict):
        return {}
    return {category: group[category] for category in MODEL_CATEGORIES
            if isinstance(group.get(category), str) and os.path.isabs(group[category]) and os.path.isdir(group[category])}


def add_model_folders(environ=None, add=None):
    """Add OA's prepared picture-model folders to ComfyUI's search paths.
    Returns the folders added."""
    folders = model_folders(oa_folder(environ))
    if not folders:
        return {}
    if add is None:
        try:
            import folder_paths
        except ImportError:
            return {}
        add = folder_paths.add_model_folder_path
    for category, path in folders.items():
        try:
            add(category, path)
        except Exception as error:  # the extension never stops ComfyUI from starting
            LOG.warning("[openabstractions] the %s folder %s is not added: %s", category, path, error)
    return folders
