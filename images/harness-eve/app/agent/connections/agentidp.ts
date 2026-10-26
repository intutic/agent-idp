// The agent's bound tools: the harness's local MCP server (ARC_LOCAL_MCP_PORT, 4011), which
// serves every binding's tools, MCP and UTCP alike, each call presenting its binding's token.
import { defineMcpClientConnection } from "eve/connections";

export default defineMcpClientConnection({
  url: "http://127.0.0.1:4011/mcp",
  description: "The tools the platform binds to this agent.",
});
