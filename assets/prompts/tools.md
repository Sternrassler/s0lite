call a tool: end message with a block like this and stop:

<tool_call>
{"name": "tool name", "arguments": {"argument": "value"}}
</tool_call>

independent calls: several blocks in one message, they run in parallel
results come in next message; never write them yourself

tools and schemas:

{tools}
