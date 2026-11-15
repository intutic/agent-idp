import json

import pytest

from agentidp_harbor.replay import ReplayError, plan

ACCESS = {"baseURL": "http://gw.sys.svc/llm/v1", "apiKeySecret": "ma-ns-run", "model": "pool-ns-coder"}


def agent(type_, **spec):
    return {"metadata": {"name": "coder"}, "spec": {"harness": {"type": type_, **spec.pop("harness", {})}, **spec}}


def test_a_claude_code_agent_replays_on_the_anthropic_api_without_v1():
    r = plan(agent("ClaudeCode"), ACCESS, "sk-run", {})
    assert r.args == ["-a", "claude-code", "-m", "anthropic/pool-ns-coder", "--base-url", "http://gw.sys.svc/llm",
                      "--api-key-name", "AGENTIDP_REPLAY_KEY", "--api-format", "anthropic_messages"]
    assert r.env == {"AGENTIDP_REPLAY_KEY": "sk-run"}
    assert r.files == {}


def test_an_openai_cli_keeps_v1_and_the_system_message_prefixes_the_instruction():
    r = plan(agent("Codex", harness={"systemMessage": "Be terse {not jinja}."}), ACCESS, "k", {})
    assert r.args[r.args.index("--base-url") + 1] == "http://gw.sys.svc/llm/v1"
    assert r.args[r.args.index("--api-format") + 1] == "openai_responses"
    assert "prompt_template_path={workdir}/prompt.j2" in r.args
    from jinja2 import Template
    assert Template(r.files["prompt.j2"]).render(instruction="Do it.") == "Be terse {not jinja}.\n\nDo it."


def test_mcp_tools_with_a_url_replay_with_their_credential_and_the_rest_are_noted():
    a = agent("ClaudeCode", tools=[
        {"name": "search", "kind": "Service", "url": "https://mcp.example/mcp", "toolBindingRef": "search-b"},
        {"name": "manual", "kind": "UTCP", "url": "https://u.example/manual"},
        {"name": "kagent", "kind": "RemoteMCPServer"},
    ])
    r = plan(a, ACCESS, "k", {"search": "Bearer t0k"})
    assert r.args[-2:] == ["--mcp-config", "{workdir}/mcp.json"]
    assert json.loads(r.files["mcp.json"]) == {"mcpServers": {"search": {
        "type": "http", "url": "https://mcp.example/mcp", "headers": {"Authorization": "Bearer t0k"}}}}
    assert len(r.notes) == 2


@pytest.mark.parametrize("type_", ["LangGraph", "Custom", "Gemini", "External"])
def test_a_class_harbor_does_not_install_is_refused_by_name(type_):
    with pytest.raises(ReplayError, match="not a CLI Harbor installs"):
        plan(agent(type_), ACCESS, "k", {})


def test_openhands_replays_on_the_sdk_and_goose_without_v1():
    oh = plan(agent("OpenHands"), ACCESS, "k", {})
    assert oh.args[:2] == ["-a", "openhands-sdk"]
    goose = plan(agent("Goose"), ACCESS, "k", {})
    assert goose.args[goose.args.index("--base-url") + 1] == "http://gw.sys.svc/llm"


def test_opencode_keeps_its_own_api():
    assert "--api-format" not in plan(agent("OpenCode"), ACCESS, "k", {}).args
