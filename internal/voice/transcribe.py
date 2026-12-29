import json
import os
from pathlib import Path
import site
import struct
import sys


def reject_network(event, _args):
    if event in {"socket.connect", "socket.getaddrinfo", "socket.gethostbyname", "socket.sendto"}:
        raise RuntimeError("This worker requires local resources.")


def installed_user_packages():
    # Isolated Python skips user-site .pth files. Use the installed packages
    # directly if the current account owns the standard user site directory.
    if sys.prefix != sys.base_prefix:
        return
    home = Path.home().resolve()
    user_site = Path(site.getusersitepackages()).resolve()
    if not user_site.is_relative_to(home) or not user_site.is_dir():
        return
    if hasattr(os, "getuid"):
        if os.getuid() != os.geteuid():
            return
        private_ancestor = False
        inside_home = [p for p in user_site.parents if p != home and p.is_relative_to(home)]
        lineage = [home, *reversed(inside_home), user_site]
        for directory in lineage:
            stat = directory.stat()
            if stat.st_uid != os.getuid() or (stat.st_mode & 0o022 and not private_ancestor):
                return
            private_ancestor = private_ancestor or stat.st_mode & 0o077 == 0
    global_sites = set(site.getsitepackages())
    index = next((i for i, path in enumerate(sys.path) if path in global_sites), len(sys.path))
    sys.path.insert(index, str(user_site))


def load_model(model_dir):
    import torch
    from funasr import AutoModel
    from funasr.models.fun_asr_nano.model import FunASRNano
    from omegaconf import OmegaConf

    torch.set_num_threads(2)
    torch.set_num_interop_threads(2)
    config = OmegaConf.load(model_dir / "config.yaml")
    if config.model != FunASRNano.__name__:
        raise ValueError("Unexpected local model.")
    config.llm_conf.init_param_path = str(model_dir / "Qwen3-0.6B")
    config.dataset_conf.ctc_tokenizer_conf.vocab_path = str(model_dir / "multilingual.tiktoken")
    config.init_param = str(model_dir / "model.pt")
    model_config = OmegaConf.to_container(config, resolve=True)
    # Supplying model_conf makes AutoModel build the registered local class.
    # It does not pass through the Hub or load a model repository's Python code.
    model_config.update(
        model_path=str(model_dir),
        device="cpu",
        ncpu=2,
        batch_size=1,
        disable_update=True,
        trust_remote_code=False,
        vad_model=None,
        punc_model=None,
        spk_model=None,
        output_dir=None,
    )
    return AutoModel(**model_config)


def transcribe(model, raw):
    import numpy
    import torch

    audio = torch.from_numpy(numpy.frombuffer(raw, dtype="<i2").astype(numpy.float32))
    audio.div_(32768.0)
    cache = {}
    result = None
    try:
        with torch.inference_mode():
            result = model.generate(input=audio, cache=cache, itn=True, llm_kwargs={"do_sample": False})
        return result[0]["text"] if result else ""
    finally:
        # AutoModel merges per-call settings into its persistent kwargs.
        model.kwargs.pop("cache", None)
        cache.clear()
        audio.zero_()
        if result is not None:
            result.clear()


def read_exact(stream, size, allow_eof=False):
    data = bytearray(size)
    view = memoryview(data)
    offset = 0
    while offset < size:
        count = stream.readinto(view[offset:])
        if not count:
            if allow_eof and offset == 0:
                return None
            raise ValueError("Incomplete frame.")
        offset += count
    return data


def serve(output):
    model = None
    sequence = 1
    while True:
        header = read_exact(sys.stdin.buffer, 16, allow_eof=True)
        if header is None:
            return
        magic, request, size = struct.unpack(">4sQI", header)
        if magic != b"TV01" or request != sequence or not 0 < size <= 960000 or size % 2:
            raise ValueError("Invalid frame.")
        pcm = read_exact(sys.stdin.buffer, size)
        try:
            if model is None:
                model = load_model(Path(sys.argv[1]))
            text = transcribe(model, pcm)
            payload = json.dumps(text, ensure_ascii=False).encode("utf-8")
            if not 0 < len(payload) <= 32768:
                raise ValueError("Invalid result.")
            output.write(struct.pack(">4sQI", b"TV01", request, len(payload)))
            output.write(payload)
            output.flush()
            del text, payload
        finally:
            pcm[:] = b"\x00" * len(pcm)
            del pcm
        sequence += 1


sys.addaudithook(reject_network)
installed_user_packages()
with os.fdopen(os.dup(1), "wb") as output:
    os.dup2(2, 1)
    serve(output)
