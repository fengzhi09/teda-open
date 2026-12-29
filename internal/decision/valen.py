"""Run the fixed Valen checkpoint as a text decision worker."""

import hashlib
import json
import math
import os
from pathlib import Path
import stat
import sys
import tempfile


_MODEL = "Valen-Team/Valen-Decision-1.5-0.8B@dc9d3924ae3f129264b89ee6ce18ec30c8defb73"
_CONTEXT_LIMIT = 16384
_MAX_QUESTIONS = 32
_MAX_CANDIDATES = 128

# Sizes and SHA-256 digests of the verified checkpoint files.
_EXPECTED = {
    "LICENSE": (11544, "bbedc3fda3305820b977265f01b8619d87570a6739de3a5582c3464840f1e57a"),
    "batching.py": (2953, "ea45d4724bcafca559fc5a2a18092918b633746771c19da6554c29bc5f2cef64"),
    "block_attention.py": (9512, "27b0a2b209a17afe13a7ecd0afd180d99ba6b873147e7b18bd1e028dea96e074"),
    "chat_template.jinja": (7755, "273d8e0e683b885071fb17e08d71e5f2a5ddfb5309756181681de4f5a1822d80"),
    "compiler.py": (16608, "72cada57ec9a50ad688e8542f52615b82a021cc60e90e80c5e147e86a823de85"),
    "config.json": (3485, "13f0d828c5a39e18bd8329231e5ad259d087bd3b83326f2c3cd8e1b26e95af93"),
    "configuration_valen.py": (1954, "29f930d193a75547bd5fa63715c0b5f3ac6acf4b5cc803f98d61713d0e951534"),
    "data_types.py": (258, "b06ce08081d8f7b2bf36abf302410a96086395e75a04f9e9b1c591db519b1641"),
    "decisions.py": (8585, "476e998b624d7222c156e8e87e3d9c07b04dafe44c412cbe95b29f9d76b9935b"),
    "grounding.py": (7040, "a40ae673819a3cc243e081bcd2020980044ad26f2ea9591d5f49b29fc855c16b"),
    "heads.py": (6605, "63b5970a8bfa121eff94d50ffd35e1fa8387f3af5abccc5f5b75381fb084fc34"),
    "model.safetensors": (1723949828, "d2808df20a2501debe47bd8bacac41d1cd33cc1a9d6f687d8dc436da9f3603bc"),
    "modeling_valen.py": (5719, "15f388154a3cf78683dcb50b8c302554dc2a554fb7b247cb54d948eb6f99b71a"),
    "processor_config.json": (1191, "d89ef49ce9cd37fbf510158e13c1ef063d9286411c1ec9049932dbe0487143b1"),
    "responses.py": (1750, "a7239109a0a466966037c690040a773a03fa0ee8476a80408cfacf79ce463a7b"),
    "runtime_model.py": (6606, "04a971069fbfb1a86315d52c294c9ac184f691f5223771efcca4454bc1be2915"),
    "schema.py": (6104, "20277d14d11542c23b45e56b22f1c1dcb27a3853b4b06af449d72b6accd95d63"),
    "tokenizer.json": (19989325, "06b9509352d2af50381ab2247e083b80d32d5c0aba91c272ca9ff729b6a0e523"),
    "tokenizer_config.json": (1164, "7488550a894dcf741616126e322ea31d66cf9457b59ec5825f4c7efdced421f8"),
}


class WorkerError(Exception):
    pass


def _verify_checkpoint(directory):
    try:
        if not directory.is_absolute() or directory.is_symlink() or not directory.is_dir():
            raise WorkerError("checkpoint_unavailable")
        if {path.name for path in directory.iterdir()} - _EXPECTED.keys():
            raise WorkerError("unsafe_checkpoint")
        for name, (size, digest) in _EXPECTED.items():
            path = directory / name
            if path.is_symlink():
                raise WorkerError("unsafe_checkpoint")
            if not path.is_file() or path.stat().st_size != size:
                raise WorkerError("checkpoint_unavailable")
            with path.open("rb") as stream:
                if hashlib.file_digest(stream, "sha256").hexdigest() != digest:
                    raise WorkerError("unsafe_checkpoint")
    except OSError:
        raise WorkerError("checkpoint_unavailable") from None


def _unique_object(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise WorkerError("invalid_json")
        result[key] = value
    return result


def _reject_nonfinite(_value):
    raise WorkerError("invalid_json")


def _text(value):
    return isinstance(value, str) and bool(value.strip())


def _parse_request(line):
    try:
        request = json.loads(line.decode("utf-8"), object_pairs_hook=_unique_object,
                             parse_constant=_reject_nonfinite)
    except (ValueError, RecursionError):
        raise WorkerError("invalid_json") from None
    if not isinstance(request, dict) or request.keys() != {"state", "questions"}:
        raise WorkerError("invalid_input")
    state, questions = request["state"], request["questions"]
    if not _text(state) or not isinstance(questions, dict) or not 1 <= len(questions) <= _MAX_QUESTIONS:
        raise WorkerError("invalid_input")
    _validate_questions(questions)
    return request


def _validate_questions(questions):
    total = 0
    for qid, question in questions.items():
        if not _text(qid) or not isinstance(question, dict):
            raise WorkerError("invalid_input")
        if question.keys() - {"type", "instructions", "criteria"} or not _text(question.get("instructions")):
            raise WorkerError("invalid_input")
        kind, criteria = question.get("type"), question.get("criteria")
        if kind == "choice":
            if not isinstance(criteria, dict) or len(criteria) < 2:
                raise WorkerError("invalid_input")
            if not all(_text(key) and _text(description) for key, description in criteria.items()):
                raise WorkerError("invalid_input")
            total += len(criteria)
        elif kind == "score":
            if not isinstance(criteria, list) or not 2 <= len(criteria) <= 10 or not all(map(_text, criteria)):
                raise WorkerError("invalid_input")
            total += len(criteria)
        elif kind == "noul" and "criteria" not in question:
            total += 2
        else:
            raise WorkerError("invalid_input")
    if total > _MAX_CANDIDATES:
        raise WorkerError("invalid_input")


def _probability(value):
    return type(value) in (float, int) and 0 <= value <= 1


def _format_answers(questions, answers):
    if not isinstance(answers, dict) or answers.keys() != questions.keys():
        raise WorkerError("inference_failed")
    result = {}
    for qid, question in questions.items():
        answer, kind = answers[qid], question["type"]
        if not isinstance(answer, dict) or answer.get("type") != kind:
            raise WorkerError("inference_failed")
        if kind == "noul":
            probability = answer.get("noul")
            if not _probability(probability):
                raise WorkerError("inference_failed")
            result[qid] = {"probability": probability}
            continue
        criteria = question["criteria"]
        keys = criteria.keys() if kind == "choice" else {str(i) for i in range(len(criteria))}
        distribution = answer.get("probabilities")
        if not isinstance(distribution, dict) or distribution.keys() != keys:
            raise WorkerError("inference_failed")
        if not all(map(_probability, distribution.values())):
            raise WorkerError("inference_failed")
        if abs(math.fsum(distribution.values()) - 1.0) > 1e-5:
            raise WorkerError("inference_failed")
        result[qid] = {"distribution": distribution}
    return result


def _load_model(site_packages, directory):
    if not site_packages.is_absolute() or not site_packages.is_dir():
        raise WorkerError("runtime_unavailable")
    _verify_checkpoint(directory)

    os.environ.update(HF_HUB_OFFLINE="1", TRANSFORMERS_OFFLINE="1",
                      HF_HUB_DISABLE_TELEMETRY="1", TOKENIZERS_PARALLELISM="false")
    sys.path.insert(0, str(site_packages))
    try:
        import torch

        if torch.version.cuda is None or not torch.cuda.is_available():
            raise WorkerError("runtime_unavailable")
        if not torch.cuda.is_bf16_supported(including_emulation=False):
            raise WorkerError("runtime_unavailable")

        from transformers import AutoModel, Qwen3VLProcessor

        directory = str(directory)
        processor = Qwen3VLProcessor.from_pretrained(directory, local_files_only=True, trust_remote_code=False)
        # The pinned local files implement the custom heads.
        model = AutoModel.from_pretrained(
            directory, local_files_only=True, trust_remote_code=True,
            use_safetensors=True, dtype="auto", attn_implementation="sdpa",
        ).to("cuda").eval()
        if model.config.valen_max_length != _CONTEXT_LIMIT:
            raise WorkerError("unsafe_checkpoint")

        dtypes = {
            "backbone": (model.backbone, torch.bfloat16),
            "decision_head": (model.head, torch.float32),
            "grounding_head": (model.grounding, torch.float32),
        }
        actual = {}
        device = torch.device("cuda", torch.cuda.current_device())
        for name, (module, expected) in dtypes.items():
            parameter_types = {(p.device, p.dtype) for p in module.parameters()}
            if parameter_types != {(device, expected)}:
                raise WorkerError("runtime_unavailable")
            actual[name] = str(next(iter(parameter_types))[1])
        metadata = {"model": _MODEL, "device": str(device), "gpu": torch.cuda.get_device_name(device),
                    "dtypes": actual, "context_limit": _CONTEXT_LIMIT}
        return model, processor, metadata
    except WorkerError:
        raise
    except Exception:
        raise WorkerError("runtime_unavailable") from None


def _infer(model, processor, request):
    try:
        response = model.predict(request, processor=processor)
        return _format_answers(request["questions"], response["answers"]), response["usage"]["input_tokens"]
    except WorkerError:
        raise
    except ValueError as error:
        message = str(error)
        if message.endswith(f"tokens exceed max_length={_CONTEXT_LIMIT}; no truncation"):
            raise WorkerError("context_length_exceeded") from None
        if message.startswith("Reserved tokenizer control token"):
            raise WorkerError("invalid_input") from None
        raise WorkerError("inference_failed") from None
    except Exception:
        raise WorkerError("inference_failed") from None


def _write_response(out, response):
    out.write(json.dumps(response, allow_nan=False, separators=(",", ":")) + "\n")
    out.flush()


def _serve(source, out, site_packages, directory):
    model = None
    for line in source:
        try:
            request = _parse_request(line)
        except WorkerError as error:
            _write_response(out, {"error": str(error)})
            continue
        if model is None:
            try:
                model, processor, _ = _load_model(site_packages, directory)
            except WorkerError as error:
                _write_response(out, {"error": str(error)})
                return
        try:
            answers, _ = _infer(model, processor, request)
            _write_response(out, {"answers": answers})
        except WorkerError as error:
            _write_response(out, {"error": str(error)})


def _fixture(root, name, size, digest):
    try:
        with os.fdopen(os.open(root / name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), "rb") as stream:
            info = os.fstat(stream.fileno())
            if not stat.S_ISREG(info.st_mode) or info.st_size != size:
                raise WorkerError("invalid_fixture")
            data = stream.read(size + 1)
    except OSError:
        raise WorkerError("invalid_fixture") from None
    if hashlib.sha256(data).hexdigest() != digest:
        raise WorkerError("invalid_fixture")
    return data


def _load_video(paths, sample_indices_fn=None):
    from transformers.video_utils import load_video

    if isinstance(paths, list):
        return list(zip(*(_load_video(path, sample_indices_fn) for path in paths)))
    return load_video(paths, backend="pyav", sample_indices_fn=sample_indices_fn)


def _self_test(site_packages, directory, fixture_root):
    if not fixture_root.is_absolute() or fixture_root.is_symlink() or not fixture_root.is_dir():
        raise WorkerError("invalid_fixture")

    image = _fixture(fixture_root, "m01.png", 931,
                     "a9fe8a7f0324ee24506fd5971d87fb4a1b41b406f529243dc555e9a0c979da06")
    video = _fixture(fixture_root, "m06.mp4", 2717,
                     "9b1bc9fb7e005114a74465c792d989e4893e80044035ff6505ca94418e66579c")

    # Copy only the verified fixtures so the decoder reads those exact bytes.
    with tempfile.TemporaryDirectory(prefix="teda-valen-fixtures-") as temporary:
        os.environ["HF_MODULES_CACHE"] = str(Path(temporary) / "modules")
        model, processor, metadata = _load_model(site_packages, directory)
        processor.video_processor.fetch_videos = _load_video
        image_path, video_path = Path(temporary) / "m01.png", Path(temporary) / "m06.mp4"
        image_path.write_bytes(image)
        video_path.write_bytes(video)
        text = {
            "state": "合成仓库记录。已验收入库六个红色盒子。",
            "questions": {
                "color": {"type": "choice", "instructions": "入库盒子是什么颜色？",
                          "criteria": {"red-box": "红色", "blue-box": "蓝色"}},
                "count": {"type": "score", "instructions": "请按入库盒子数量选档。",
                          "criteria": ["零个", "一到五个", "六个及以上"]},
                "accepted": {"type": "noul", "instructions": "这些盒子已验收入库吗？"},
            },
        }
        image_questions = {
            "color": {"type": "choice", "instructions": "画面中的色块是什么颜色？",
                      "criteria": {"a": "红色", "b": "绿色", "c": "蓝色", "d": "没有色块"}},
            "tag": {"type": "choice", "instructions": "按各标签的标准判定画面。",
                    "criteria": {"a": "左侧有色块", "b": "右侧有色块", "c": "画面没有可见色块"}},
            "rule": {"type": "choice", "instructions": "只有绿色色块在左半边才达标。证据缺失时拒判。",
                     "criteria": {"a": "达标", "b": "明确不达标", "c": "图像证据不足"}},
        }
        video_questions = {
            "sequence": {"type": "choice", "instructions": "先后出现了什么颜色？",
                         "criteria": {"a": "先红后绿", "b": "先绿后红", "c": "前后同色", "d": "无法判断"}},
            "rule": {"type": "choice", "instructions": "规定初段显示红色、末段显示绿色。视频中只有符合顺序才达标。",
                     "criteria": {"a": "达标", "b": "不达标", "c": "证据不足"}},
        }
        cases = (
            ("text", text, {"color": "red-box", "count": "2", "accepted": True}),
            ("image", _media_request("这是合成质检图。请只依据实际画面回答。",
                                      "image_url", image_path, image_questions),
             {"color": "a", "tag": "a", "rule": "b"}),
            ("video", _media_request("这是合成质检视频。请仅按帧的时间次序判断。",
                                      "video_url", video_path, video_questions),
             {"sequence": "a", "rule": "a"}),
        )
        results = {}
        for kind, request, expected in cases:
            answers, input_tokens = _infer(model, processor, request)
            selected = {}
            for qid, answer in answers.items():
                if "probability" in answer:
                    selected[qid] = answer["probability"] >= 0.5
                else:
                    selected[qid] = max(answer["distribution"], key=answer["distribution"].get)
            results[kind] = {"input_tokens": input_tokens, "answers": answers,
                             "selected": selected, "expected": expected, "pass": selected == expected}
    return {**metadata, "cases": results, "pass": all(case["pass"] for case in results.values())}


def _media_request(state, kind, path, questions):
    content = [{"type": "text", "text": state}, {"type": kind, kind: {"url": str(path)}}]
    return {"state": {"messages": [{"role": "user", "content": content}]}, "questions": questions}


def main(args):
    protocol_fd = os.dup(1)
    os.dup2(2, 1)
    sys.stdout = sys.stderr
    with os.fdopen(protocol_fd, "w", encoding="utf-8") as out:
        try:
            if len(args) == 2:
                _serve(sys.stdin.buffer, out, Path(args[0]), Path(args[1]))
                return 0
            if len(args) == 4 and args[2] == "--self-test":
                result = _self_test(Path(args[0]), Path(args[1]), Path(args[3]))
                _write_response(out, result)
                return 0 if result["pass"] else 1
            raise WorkerError("invalid_input")
        except (KeyboardInterrupt, BrokenPipeError):
            return 1
        except WorkerError as error:
            _write_response(out, {"error": str(error)})
            return 1


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
