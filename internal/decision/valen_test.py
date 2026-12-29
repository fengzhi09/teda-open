import hashlib
import io
import json
from pathlib import Path
import tempfile
import unittest

import valen


class ValenProtocolTest(unittest.TestCase):
    def setUp(self):
        self.questions = {
            "颜色": {"type": "choice", "instructions": "看颜色", "criteria": {"x/y": "红", "蓝": "蓝"}},
            "count": {"type": "score", "instructions": "看数量", "criteria": ["少", "多"]},
            "yes": {"type": "noul", "instructions": "存在吗？"},
        }
        self.request = {"state": "一个合成状态", "questions": self.questions}

    def test_uses_teda_answer_shapes(self):
        self.assertEqual(valen._parse_request(json.dumps(self.request).encode()), self.request)
        answers = {
            "颜色": {"type": "choice", "probabilities": {"x/y": 0.8, "蓝": 0.2}},
            "count": {"type": "score", "probabilities": {"0": 0.4, "1": 0.6}},
            "yes": {"type": "noul", "noul": 0.9},
        }
        self.assertEqual(valen._format_answers(self.questions, answers), {
            "颜色": {"distribution": {"x/y": 0.8, "蓝": 0.2}},
            "count": {"distribution": {"0": 0.4, "1": 0.6}},
            "yes": {"probability": 0.9},
        })

        for invalid in ({"x/y": 0.8, "wrong": 0.2}, {"x/y": 0.8, "蓝": 0.8}, {"x/y": float("nan"), "蓝": 0.8}):
            answers["颜色"]["probabilities"] = invalid
            with self.subTest(invalid=invalid), self.assertRaisesRegex(valen.WorkerError, "^inference_failed$"):
                valen._format_answers(self.questions, answers)

    def test_worker_rejects_media_before_loading(self):
        media = {"messages": [{"role": "user", "content": [{"type": "image_url",
                  "image_url": {"url": "/test/private.png"}}]}]}
        extended = [
            {**self.request, "state": media},
            {**self.request, "images": ["/test/private.png"]},
            {**self.request, "questions": {"where": {"type": "bbox", "instructions": "定位"}}},
        ]
        lines = [b'{"state":NaN}', b'{"state":"synthetic","state":"duplicate"}']
        lines += [json.dumps(request).encode() for request in extended + [self.request]]
        output = io.StringIO()
        valen._serve(lines, output, Path("invalid-site-packages"), Path("invalid-checkpoint"))
        self.assertEqual([json.loads(line) for line in output.getvalue().splitlines()], [
            {"error": "invalid_json"}, {"error": "invalid_json"},
            {"error": "invalid_input"}, {"error": "invalid_input"}, {"error": "invalid_input"},
            {"error": "runtime_unavailable"},
        ])

    def test_fixture_requires_exact_bytes_and_refuses_symlinks(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            file = root / "source.png"
            file.write_bytes(b"abc")
            digest = hashlib.sha256(b"abc").hexdigest()
            self.assertEqual(valen._fixture(root, file.name, 3, digest), b"abc")
            (root / "alias.png").symlink_to(file)
            for name, expected in (("source.png", "bad digest"), ("alias.png", digest)):
                with self.subTest(name=name), self.assertRaisesRegex(valen.WorkerError, "^invalid_fixture$"):
                    valen._fixture(root, name, 3, expected)


if __name__ == "__main__":
    unittest.main()
