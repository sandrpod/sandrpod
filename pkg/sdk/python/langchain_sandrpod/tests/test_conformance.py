"""langchain's sandbox conformance suite, run against a live SandrPod sandbox.

Skipped unless ``SANDRPOD_TEST_SANDBOX`` names a running sandbox, reached with
the usual ``SANDRPOD_API_URL`` / ``SANDRPOD_API_TOKEN``. ``scripts/
test-langchain.sh`` starts a server and an agent and sets all three.
"""

from __future__ import annotations

import functools
import os
import uuid

import pytest
from langchain_tests.integration_tests import SandboxIntegrationTests

from langchain_sandrpod.sandbox import SandrPodSandbox

SANDBOX = os.environ.get("SANDRPOD_TEST_SANDBOX", "")

# langchain-tests 1.2.0 predates parts of the deepagents 0.7 backend contract.
# Where the two disagree we follow deepagents, whose own BaseSandbox fails the
# same seven tests. Strict, so an updated suite turns these red and they go.
OUTDATED = {
    "test_write_existing_file_fails": "deepagents 0.7: write overwrites",
    "test_glob": "deepagents returns absolute paths, the test expects relative",
    "test_glob_basic_pattern": "expects relative paths",
    "test_glob_with_directories": "expects directories; deepagents: files only",
    "test_glob_hidden_files_explicitly": "expects relative paths",
    "test_glob_with_character_class": "expects relative paths",
    "test_glob_with_question_mark": "expects relative paths",
}

ROOT = f"/tmp/sandrpod-conformance-{uuid.uuid4().hex[:8]}/"


@pytest.mark.skipif(not SANDBOX, reason="SANDRPOD_TEST_SANDBOX is not set")
class TestSandrPodConformance(SandboxIntegrationTests):
    @property
    def sandbox_root_dir(self) -> str:
        return ROOT

    @pytest.fixture(scope="class")
    def sandbox(self):
        sb = SandrPodSandbox(sandbox_name=SANDBOX)
        yield sb
        sb.delete(ROOT.rstrip("/"))
        sb.close()


def _expect_failure(name: str, reason: str):
    # A wrapper, because marking the inherited function would mark the base class.
    base = getattr(SandboxIntegrationTests, name)

    @pytest.mark.xfail(reason=reason, strict=True)
    @functools.wraps(base)
    def test(self, *args, **kwargs):
        return base(self, *args, **kwargs)

    return test


for _name, _reason in OUTDATED.items():
    setattr(TestSandrPodConformance, _name, _expect_failure(_name, _reason))
