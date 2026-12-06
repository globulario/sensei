# Dialogue Workflow

Questions and answers are dialogue artifacts, not Evidence.

Generate questions only from grounded closure blockers:

```bash
sensei generate-questions --closure <closure.yaml> --claims <claims.yaml> --graph-nt <awareness.nt> --created-at <RFC3339> --output <dialogue.yaml>
```

Record the architect's exact statement:

```bash
sensei record-answer --dialogue <dialogue.yaml> --question <id> --statement <text> --classification <type> --author-role <role> --recorded-at <RFC3339> --output <dialogue.yaml>
```

Then adjudicate separately. For a task's dialogue, adjudication goes only
through the identity-verified question disposition owner, which requires
`grant.sensei.question_disposition` and binds the exact recorded answer:

```bash
sensei disposition-question --repo <checkout> --question <id> --disposition answered --reusability <reusable_candidate|task_local> --answer-id <answer-id> --rationale <why>
```

`sensei adjudicate-answer` is deprecated (removal 2027-03-01) and is for offline
dialogues only; it refuses a dialogue inside a task directory. Never infer adjudication from an architect's
acceptance message.

Do not paraphrase an answer into a stronger claim. Do not treat a recorded
answer as proof of runtime behavior, file contents, or historical fact.
