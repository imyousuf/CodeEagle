# Agent-eval baseline (development subset), 2026-12-09

Haiku 5.5 on the owner's subscription, `claude -p --safe-mode`, one repetition,
judged by Opus against each question's rubric. Arm A has grep, rg, find and
Read; arm B-cli adds `codeeagle` on PATH with the bare arm prompt ("available,
use when useful"). CodeEagle at main 14a89a9 (CodeEagle set) and 14a89a9's
B1 build (opal set). The opal questions and answers stay outside the repo.

| Set | Arm | Runs ok | Rubric score | Answered | Required-file recall | Median tool calls | Median tokens |
|---|---|---|---|---|---|---|---|
| CodeEagle (10) | A | 10/10 | 0.93 | 10/10 | 0.97 | 13.5 | 127,176 |
| CodeEagle (10) | B-cli | 9/10 | 0.89 | 8/9 | 0.94 | 12 | 113,158 |
| opal (10) | A | 10/10 | 0.66 | 7/10 | 1.00 | 20.5 | 236,230 |
| opal (10) | B-cli | 8/10 | 0.65 | 6/8 | 1.00 | 20 | 232,360 |

Paired B minus A rubric score: -0.037 (CodeEagle, 9 pairs), -0.052 (opal, 8 pairs).

Findings:
- The agent made no `codeeagle` calls in either set, so arm B equals arm A within
  noise. Agent guidance (activity D1) gates every gain this plan targets.
- The opal questions are much harder for grep alone (0.66 vs 0.93), so correctness
  as well as tokens has room to improve there.
- Three B-cli runs failed on a stream-parser bug (string `message` on
  `permission_denied` events), since fixed.
- The hallucinated-citation counts (137 and 240) are implausibly high and need a
  check of how the grader resolves cited paths before the final run.

Retrieval baselines (deterministic, recall at 10, same day):
- CodeEagle set, 28 questions: CodeEagle 0.28 with G2 under review (0.14 at main
  before G2), grep 0.29, at about 2% of grep's characters.
- opal set, 59 questions: CodeEagle 0.04, grep 0.06; 970 vs 1,602,253 characters
  per question.
