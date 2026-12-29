import asyncio
import base64
import fcntl
import hashlib
import json
import os
from pathlib import Path
import resource
import sys
import tarfile
import tempfile


FRAME_LIMIT = 2 * 1024 * 1024
RUNTIME_FILES = {
    ".complete", "boxlite-shim", "boxlite-guest", "bwrap", "debugfs",
    "guest-mke2fs", "guest-resize2fs", "libkrunfw.so.5", "mke2fs",
}
VERSIONS = {
    "acpx": "0.26.0",
    "mcode": "0.8.8",
    "codex": "0.177.4",
    "codex-acp": "2.16.0",
}


def send(kind, **fields):
    print(json.dumps(dict(kind=kind, **fields), ensure_ascii=True), flush=True)


def digest(path):
    if not path.is_file() or path.is_symlink():
        raise ValueError("Expected a regular file: " + path.name)
    with path.open("rb") as file:
        return hashlib.file_digest(file, "sha256").hexdigest()


def verify_inputs(registration):
    if sys.platform != "linux" or os.getuid() == 0:
        raise ValueError("BoxLite requires a supported Linux host and a non-root user")
    if not os.access("/dev/kvm", os.R_OK | os.W_OK):
        raise ValueError("BoxLite requires read/write access to /dev/kvm")
    global boxlite
    sdk = Path(sys.argv[1])
    native = list((sdk / "boxlite").glob("boxlite.*.so"))
    if len(native) != 1 or digest(native[0]) != registration["sdk_sha256"]:
        raise ValueError("BoxLite SDK digest mismatch")
    sys.path.insert(0, str(sdk))
    import boxlite
    if boxlite.__version__ != "0.11.0":
        raise ValueError("BoxLite 0.11.0 is required")
    arch = {"aarch64": "arm64", "x86_64": "amd64"}.get(os.uname().machine)
    if arch is None:
        raise ValueError("Unsupported host architecture")
    directory = Path(os.environ["BOXLITE_RUNTIME_DIR"])
    if set(registration["runtime_files"]) != RUNTIME_FILES or {p.name for p in directory.iterdir()} != RUNTIME_FILES:
        raise ValueError("BoxLite runtime registration is incomplete")
    for name, want in registration["runtime_files"].items():
        if digest(directory / name) != want:
            raise ValueError("BoxLite runtime digest mismatch: " + name)
    if Path(boxlite.boxlite.__file__) != native[0]:
        raise ValueError("Unexpected BoxLite SDK loader path")
    if registration.get("jailer") and digest(Path(registration["jailer"])) != registration["jailer_sha256"]:
        raise ValueError("Bubblewrap digest mismatch")

    image = Path(registration["image"])
    index = image / "index.json"
    if digest(index) != registration["index_sha256"]:
        raise ValueError("OCI index digest mismatch")
    if json.loads((image / "oci-layout").read_bytes()) != {"imageLayoutVersion": "1.0.0"}:
        raise ValueError("Unsupported OCI layout")
    manifests = json.loads(index.read_bytes())["manifests"]
    if len(manifests) != 1:
        raise ValueError("Register one OCI manifest for the execution host")
    manifest = manifests[0]
    platform = manifest["platform"]
    if platform["os"] != "linux" or platform["architecture"] != arch:
        raise ValueError("OCI guest platform does not match the execution host")

    def blob(descriptor):
        algo, value = descriptor["digest"].split(":")
        if algo != "sha256" or len(value) != 64 or any(c not in "0123456789abcdef" for c in value):
            raise ValueError("Unsupported OCI digest")
        path = image / "blobs" / "sha256" / value
        if digest(path) != value or path.stat().st_size != descriptor["size"]:
            raise ValueError("OCI blob digest mismatch")
        return path

    contents = json.loads(blob(manifest).read_bytes())
    config = json.loads(blob(contents["config"]).read_bytes())
    if config["architecture"] != arch or config["os"] != "linux":
        raise ValueError("OCI guest configuration does not match the execution host")
    for layer in contents["layers"]:
        blob(layer)
    return arch, manifest["digest"]


def proc_status(path):
    return dict(line.split(":\t", 1) for line in path.read_text().splitlines() if ":\t" in line)


def verify_shim(pid, wanted_digest):
    base = Path("/proc")
    inherited_filters = int(proc_status(base / "self" / "status").get("Seccomp_filters", "0"))
    todo = [str(pid)]
    checked = set()
    while todo:
        pid = todo.pop()
        if pid in checked:
            continue
        checked.add(pid)
        proc = base / pid
        try:
            threads = list((proc / "task").iterdir())
            if os.readlink(proc / "exe").endswith("/boxlite-shim"):
                with (proc / "exe").open("rb") as file:
                    actual = hashlib.file_digest(file, "sha256").hexdigest()
                if actual != wanted_digest:
                    raise ValueError("Running BoxLite shim digest mismatch")
                for thread in threads:
                    data = proc_status(thread / "status")
                    if data.get("NoNewPrivs") != "1" or data.get("Seccomp") != "2" or int(data.get("Seccomp_filters", "0")) <= inherited_filters:
                        raise ValueError("BoxLite shim thread lacks seccomp or no-new-privileges")
                if threads:
                    return
            else:
                for thread in threads:
                    todo.extend((thread / "children").read_text().split())
        except FileNotFoundError:
            continue
    raise ValueError("BoxLite shim process could not be verified")


async def lines(stream):
    data = ""
    async for chunk in stream:
        data += chunk.decode() if isinstance(chunk, bytes) else chunk
        while "\n" in data:
            line, data = data.split("\n", 1)
            if len(line) > FRAME_LIMIT:
                raise ValueError("Guest output line too large")
            yield line
        if len(data) > FRAME_LIMIT:
            raise ValueError("Guest output line too large")
    if data:
        yield data


async def command(box, command, *args, user="0:0", timeout=20):
    proc = await box.exec(command, list(args), user=user, timeout_secs=timeout)
    async def collect(stream):
        output = []
        async for line in lines(stream):
            if len(output) == 32:
                raise ValueError("Guest probe output too large")
            output.append(line)
        return "\n".join(output)
    stdout, stderr, status = await asyncio.gather(collect(proc.stdout()), collect(proc.stderr()), proc.wait())
    if status.exit_code != 0:
        raise ValueError(f"Guest command failed: {command} ({status.exit_code})")
    return stdout.strip()


async def seed_files(box, request):
    if request.get("workspace"):
        await box.copy_in(request["workspace"] + "/.", "/teda/work")
        await command(box, "/bin/chown", "-R", "1000:1000", "/teda/work")
    references = request.get("read_only") or []
    if references:
        await command(box, "/bin/mkdir", "-p", "/teda/read")
    for index, path in enumerate(references):
        destination = f"/teda/read/{index}"
        await command(box, "/bin/mkdir", "-p", destination)
        await box.copy_in(path + "/.", destination)
        await command(box, "/bin/chown", "-R", "0:0", destination)
        await command(box, "/bin/chmod", "-R", "a+rX,a-w", destination)
        await command(box, "/bin/sh", "-ec", 'test ! -w "$1"', "sh", destination, user="1000:1000")


def extract(archive, candidate, budget):
    candidate = Path(candidate)
    candidate.mkdir(mode=0o700)
    entries = set()
    size = 0
    files = 0
    with tarfile.open(fileobj=archive, mode="r:") as source:
        for entry in source:
            path = Path(entry.name)
            if path.is_absolute() or ".." in path.parts or path in entries:
                raise ValueError("Invalid candidate archive path")
            if not path.parts and entry.isdir():
                continue
            entries.add(path)
            if len(entries) > budget["MaxFiles"] * 2:
                raise ValueError("Candidate archive exceeded copy_max_files")
            output = candidate / path
            if entry.isdir():
                output.mkdir(mode=0o700)
                continue
            if not entry.isfile():
                raise ValueError("Candidate archive includes a non-regular file")
            if entry.mode & ~0o777:
                raise ValueError("Candidate file includes special permission bits")
            files += 1
            if files > budget["MaxFiles"]:
                raise ValueError("Candidate archive exceeded copy_max_files")
            if not 0 <= entry.size <= budget["MaxFileBytes"]:
                raise ValueError("Candidate archive exceeded copy_max_file_bytes")
            size += entry.size
            if size > budget["MaxTotalBytes"]:
                raise ValueError("Candidate archive exceeded copy_max_total_bytes")
            with output.open("xb") as file, source.extractfile(entry) as content:
                while block := content.read(65536):
                    file.write(block)
            output.chmod(entry.mode)


async def export_candidate(box, request):
    budget = request["tree_budget"]
    archive_limit = budget["MaxTotalBytes"] + budget["MaxFiles"] * 2048 + 10240
    proc = await box.exec("/bin/bash", ["-o", "pipefail", "-ec",
        "tar --format=ustar -cf - -C /teda/work . | base64 -w 4096"],
        user="0:0", timeout_secs=request["timeout"])
    with tempfile.TemporaryFile() as archive:
        async def receive():
            async for line in lines(proc.stdout()):
                block = base64.b64decode(line, validate=True)
                if archive.tell() + len(block) > archive_limit:
                    raise ValueError("Candidate archive exceeded transfer budget")
                archive.write(block)
        async def stderr():
            async for _ in lines(proc.stderr()):
                pass
        _, _, status = await asyncio.gather(receive(), stderr(), proc.wait())
        if status.exit_code != 0:
            raise ValueError("Guest candidate export failed")
        archive.seek(0)
        extract(archive, request["candidate"], budget)


async def isolated(box, registration):
    verify_shim((await box.info()).state.pid, registration["runtime_files"]["boxlite-shim"])
    return await command(box, "/bin/sh", "-ec",
        'test "$(wc -l </proc/net/route)" -eq 1; '
        "awk 'NF && $NF != \"lo\" { exit 1 }' /proc/net/ipv6_route; "
        "cat /proc/sys/kernel/random/boot_id")


async def run_agent(box, request, replies, assets):
    for name in ("guest-agent.sh", "guest-relay.mjs"):
        await box.copy_in(str(assets / name), "/teda/" + name)
    await command(box, "/bin/sh", "-ec",
                  'mkdir -p /teda/home /teda/work; chown 1000:1000 /teda/home /teda/work; '
                  'chmod 0755 /teda /teda/guest-agent.sh /teda/guest-relay.mjs; chmod 0700 /teda/home /teda/work; '
                  'printf secret >/teda/host-only; chmod 0600 /teda/host-only')
    await command(box, "/bin/sh", "-ec", 'test ! -r /teda/host-only; test ! -w /teda; touch /teda/home/probe',
                  user="1000:1000")
    await seed_files(box, request)
    send("file_boundary_verified")

    relay = await box.exec("node", ["/teda/guest-relay.mjs"], user="0:0", timeout_secs=request["timeout"] + 10)
    relay_input = relay.stdin()
    relay_output = lines(relay.stdout())
    if await asyncio.wait_for(anext(relay_output), 8) != "READY":
        raise ValueError("Guest relay unavailable")
    send("relay_ready")

    turn_finished = False
    host_reply_done = asyncio.Event()
    host_reply_done.set()

    async def bridge():
        async for line in relay_output:
            message = json.loads(line)
            if not turn_finished:
                host_reply_done.clear()
                send("request", **message)
                data = await replies.get()
                if not data:
                    raise ValueError("Host authorization channel closed")
                reply = json.loads(data)
                if reply["id"] != message["id"]:
                    raise ValueError("Host response ID mismatch")
            if turn_finished:
                denied = dict(id=message["id"], status=403, headers={}, body="")
                data = (json.dumps(denied) + "\n").encode("utf-8")
            await relay_input.send_input(data)
            host_reply_done.set()
        raise ValueError("Guest relay stopped")

    async def agent_turn():
        nonlocal turn_finished
        proc = await box.exec("/bin/sh", ["/teda/guest-agent.sh", request["agent"], "mcp" if request["mcp"] else ""],
                              user="1000:1000", timeout_secs=request["timeout"])
        agent_input = proc.stdin()
        await agent_input.send_input(request["prompt"].encode("utf-8"))
        await agent_input.close()

        async def events():
            nonlocal turn_finished
            async for line in lines(proc.stdout()):
                event = json.loads(line)
                if not isinstance(event, dict):
                    raise ValueError("Unexpected acpx output")
                result = event.get("result")
                if isinstance(result, dict) and isinstance(result.get("stopReason"), str) and result["stopReason"]:
                    turn_finished = True
                send("acpx", event=event)

        async def stderr():
            async for _ in lines(proc.stderr()):
                pass

        _, _, status = await asyncio.gather(events(), stderr(), proc.wait())
        turn_finished = True
        # Keep the host pipe open for a request already sent before the turn ended.
        await host_reply_done.wait()
        send("agent_exit", code=status.exit_code)
        return status.exit_code

    bridge_task = asyncio.create_task(bridge())
    agent_task = asyncio.create_task(agent_turn())
    try:
        done, _ = await asyncio.wait((bridge_task, agent_task), return_when=asyncio.FIRST_COMPLETED)
        if bridge_task in done:
            bridge_task.result()
        return agent_task.result()
    finally:
        bridge_task.cancel()
        agent_task.cancel()
        await asyncio.gather(bridge_task, agent_task, return_exceptions=True)
        await relay_input.close()


async def run(request, replies):
    registration = request["registration"]
    arch, image_digest = verify_inputs(registration)
    send("registered", host_arch=arch, guest_arch=arch, image_digest=image_digest,
         boxlite_version=boxlite.__version__, shim_sha256=registration["runtime_files"]["boxlite-shim"])
    state = Path(registration["state"])
    checking = request["mode"] == "check"
    if checking:
        if not (state / "runtime").is_dir():
            raise ValueError("BoxLite runtime state is unavailable")
    else:
        state.mkdir(mode=0o700, exist_ok=True)
    if state.is_symlink() or state.stat().st_uid != os.getuid() or state.stat().st_mode & 0o077:
        raise ValueError("BoxLite state must be private")
    lock_flags = os.O_CLOEXEC | os.O_NOFOLLOW | os.O_RDWR
    if not checking:
        lock_flags |= os.O_CREAT
    lock_fd = os.open(state / "manager.lock", lock_flags, 0o600)
    with os.fdopen(lock_fd, "r+b") as lock:
        while True:
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
                break
            except BlockingIOError:
                await asyncio.sleep(0.1)
        runtime = boxlite.Boxlite(boxlite.Options(home_dir=str(state / "runtime")))
        if await runtime.list_info():
            raise ValueError("Previous BoxLite instance requires reconciliation")
        if checking:
            send("empty")
            return
        security = boxlite.SecurityOptions.standard()
        if not security.seccomp_enabled or not security.jailer_enabled:
            raise ValueError("BoxLite requires jailer and seccomp")
        options = boxlite.BoxOptions(
            rootfs_path=registration["image"], cpus=1, memory_mib=1536, disk_size_gb=4,
            network=boxlite.NetworkSpec(outbound=boxlite.OutboundNetworkSpec(mode="disabled")),
            advanced=boxlite.AdvancedBoxOptions(security=security),
            detach=True, auto_delete=0, entrypoint=["/bin/sleep"], cmd=[str(request["timeout"] + 80)],
        )
        send("allocating")
        box = await runtime.create(options, name=request["name"])
        try:
            send("allocated", instance_id=box.id)
            await box.start()
            boot = await isolated(box, registration)
            send("isolated", instance_id=box.id, boot_id=boot)
            versions = {}
            for tool in ("acpx", "mcode") if request["agent"] == "mcode" else ("acpx", "codex", "codex-acp"):
                output = await command(box, tool, "--version")
                if output.split()[-1] != VERSIONS[tool]:
                    raise ValueError("Unexpected guest tool version: " + tool)
                versions[tool] = VERSIONS[tool]
            send("versions", versions=versions)
            if request["mode"] == "turn":
                exit_code = await run_agent(box, request, replies, Path(__file__).parent)
                if exit_code == 0 and request.get("candidate"):
                    await box.stop()
                    box = await runtime.get(box.id)
                    await box.start()
                    if await isolated(box, registration) == boot:
                        raise ValueError("Guest writer shutdown could not be confirmed")
                    await export_candidate(box, request)
                    send("exported")
        finally:
            await runtime.remove(box.id, force=True)
            if await runtime.get(box.id) is not None:
                raise ValueError("BoxLite instance still exists after removal")
            send("removed", instance_id=box.id)


async def main():
    resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
    loop = asyncio.get_running_loop()
    reader = asyncio.StreamReader(limit=FRAME_LIMIT)
    await loop.connect_read_pipe(lambda: asyncio.StreamReaderProtocol(reader), sys.stdin)
    request = json.loads(await reader.readline())
    if request["agent"] not in ("mcode", "codex") or request["mode"] not in ("probe", "turn", "check"):
        raise ValueError("Unsupported BoxLite operation")
    if not 1 <= request["timeout"] <= 3600:
        raise ValueError("Invalid BoxLite timeout")
    replies = asyncio.Queue(maxsize=1)

    async def read_replies():
        while data := await reader.readline():
            await replies.put(data)

    feed = asyncio.create_task(read_replies())
    work = asyncio.create_task(run(request, replies))
    try:
        done, _ = await asyncio.wait((feed, work), return_when=asyncio.FIRST_COMPLETED)
        if work in done:
            work.result()
        else:
            feed.result()
            raise ValueError("Host authorization channel closed")
    finally:
        feed.cancel()
        if not work.done():
            work.cancel()
        await asyncio.gather(feed, work, return_exceptions=True)


if __name__ == "__main__":
    try:
        asyncio.run(main())
    except Exception as error:
        if isinstance(error, ValueError):
            send("failure", error=str(error))
        else:
            send("failure", error="BoxLite worker failed (" + type(error).__name__ + ")")
        sys.exit(1)
