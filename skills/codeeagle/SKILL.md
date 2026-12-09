---
name: codeeagle
description: Discover indexed code with compact, cited CodeEagle answers. Use first for definitions, callers, references, tests, package context, literal search and cross-service paths.
allowed-tools: Bash(codeeagle *)
---

# CodeEagle code discovery

The repository is indexed by CodeEagle. Prefer it over grep and whole-file reads.
Each call returns a short budgeted block with path:line evidence. Start with the
question you need answered; a separate status call is unnecessary.

| Need | CLI command |
| --- | --- |
| Definition or one function's body | `codeeagle def NAME --body` |
| Call sites across packages and interfaces | `codeeagle callers A,B` |
| References | `codeeagle refs A,B` |
| Implementations of an interface | `codeeagle impls NAME` |
| Tests for a symbol or file | `codeeagle tests TARGET` |
| A change's graph impact | `codeeagle impact NAME` |
| Package context | `codeeagle pkg PATH` |
| File symbols and signatures | `codeeagle outline PATH` |
| Callers, callees and tests together | `codeeagle explain NAME` |
| Literal strings, env vars or URLs grouped by function | `codeeagle search 'TEXT'` |
| Where something is handled | `codeeagle where 'QUESTION'` |
| Cross-service paths | `codeeagle flow 'ENDPOINT_OR_SYMBOL'` |
| Environment key definitions, reads and defaults | `codeeagle config KEY` |

Batch symbol names comma-separated when supported; inspect tool schemas for MCP
argument names. Use def --body instead of reading a file for one function.
Keep compact text for discovery; use --json only when structured data is needed.
If a result is truncated, expand only the relevant target using its budget/limit
options. Respect unresolved evidence and freshness markers: they are not proof
of a resolved relationship or absence.

Read only missing lines with offset/limit; read whole files when needed to edit.
Fall back to grep when CodeEagle returns nothing relevant or says not indexed.
Stop once you can answer with citations, usually within six calls. Do not
re-verify evidence CodeEagle already supplied with path:line.

MCP defaults to `code`: the 13 verbs above. `codeeagle mcp serve --tools verbs`
exposes document find/brief/show; `--tools all` retains the full legacy tool
surface, including planner and available meeting tools. The persistent setting
is `mcp.tools`. MCP config is environment-key lookup, not project configuration.
Run `codeeagle guide` to print a short project CLAUDE.md snippet.
