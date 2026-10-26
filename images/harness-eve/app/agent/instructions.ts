// The platform's system message (AGENTIDP_SYSTEM_MESSAGE), read when a session starts.
import { defineDynamic } from "eve";
import { defineInstructions } from "eve/instructions";

export default defineDynamic({
  events: {
    "session.started": () => defineInstructions({
      content: process.env.AGENTIDP_SYSTEM_MESSAGE || "You are a helpful assistant built with eve. Answer concisely.",
    }),
  },
});
