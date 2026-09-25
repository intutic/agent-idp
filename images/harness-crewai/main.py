#!/usr/bin/env python3
"""harness-crewai: the CrewAI catalog harness on arc-shim.

Each turn runs a one-agent, one-task Crew: the agent's backstory is the system message, the
task carries the contextId's history and the prompt, and the crew's LLM is CrewAI's own
`LLM` pointed at AGENTIDP_MODEL_BASE_URL as an OpenAI-compatible provider. CrewAI's telemetry
is turned off in the image (the sandbox has no route out anyway).
"""

import arc_shim
from crewai import LLM, Agent, Crew, Task

SYSTEM_MESSAGE = "You are a helpful assistant built with CrewAI. Answer concisely."


def _transcript(history):
    if not history:
        return ""
    lines = [f"{'User' if t['role'] == 'user' else 'Assistant'}: {t['content']}" for t in history]
    return "Conversation so far:\n" + "\n".join(lines) + "\n\n"


class CrewAIAdapter(arc_shim.Adapter):
    name = "harness-crewai"
    description = "CrewAI agent: a single-agent crew over an OpenAI-compatible model, multi-turn per contextId."
    version = "0.1.0"
    skills = [{"id": "chat", "name": "chat", "description": "Crew-driven answer to a prompt", "tags": ["chat", "crewai"]}]

    def reply(self, prompt, history, session_id, context_id):
        llm = LLM(model=f"openai/{self.rt.model_name}", base_url=self.rt.model_base_url, api_key=self.rt.api_key)
        agent = Agent(role="Assistant", goal="Answer the user's request accurately and concisely.",
                      backstory=self.rt.system_message, llm=llm, verbose=False, allow_delegation=False)
        task = Task(description=_transcript(history) + "User: " + prompt,
                    expected_output="A direct, concise answer to the user's latest message.", agent=agent)
        crew = Crew(agents=[agent], tasks=[task], verbose=False)
        result = crew.kickoff()
        return getattr(result, "raw", None) or str(result)


if __name__ == "__main__":
    arc_shim.serve(CrewAIAdapter, SYSTEM_MESSAGE)
