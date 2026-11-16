# Draft: a base URL for Puter's OpenAI and Anthropic providers

Not posted. To post on HeyPuter/puter once the maintainers say yes (see provider-hub part 2,
slice 21, and the "Drop Puter's model adapter" row in [deferred.md](../roadmap/deferred.md)).

---

**Title:** Self-hosting: a configurable base URL for the OpenAI and Anthropic chat providers

**What we are trying to do**

We run Puter 26.11 beside a platform that serves models through an OpenAI-compatible gateway
(LiteLLM behind an API gateway), with a key per application and a budget on each key. We would
like Puter's AI to use that gateway: one place to meter, budget and govern model calls for every
application in the cluster.

**What stops us**

`OpenAiChatCompletionsProvider` and `OpenAiChatResponsesProvider` take only `apiKey`
(`new OpenAI({ apiKey })`), and the Claude provider builds its client the same way, so their calls
always go to api.openai.com and api.anthropic.com. The only provider with a configurable endpoint
is Ollama's (`providers.ollama.apiBaseUrl`), which lists models from `<base>/api/tags` and calls the
OpenAI API under `<base>/v1` with the fixed key `ollama`.

Today we put a small adapter in front of the gateway that answers as an Ollama: it lists the one
model the key allows and forwards `/v1/*` with the real key. It works, but it is one more thing to
run, the model shows as "(Ollama)" and is metered at zero cost, and the adapter has to be reachable
by Puter alone because Puter sends no credential.

**Proposal**

An optional `baseURL` beside `apiKey` for `openai-completion` (and the Responses provider) and for
`claude`, passed to the SDK clients, which already accept one:

```json
"providers": {
    "openai-completion": { "apiKey": "sk-...", "baseURL": "http://gateway.example/llm/v1" },
    "claude":            { "apiKey": "sk-...", "baseURL": "http://gateway.example/llm" }
}
```

Optionally, a `models` list to override the catalog when the endpoint serves only some models.

We are glad to send the pull request if this direction is welcome.
