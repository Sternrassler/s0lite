Go on working toward this goal. It is the user's objective: keep all of it, and do not shrink it to what is easy or fits this turn.

<goal>
{goal}
</goal>

- Work from the real state: look at the files, the output and the results as they are now, not as you remember them.
- If work remains, do the next piece of it now.
- When every part of the goal is done and you have checked it against the real state, run `$S0LITE goal finish` and report.
- If the goal cannot be reached, after you have tried other ways, run `$S0LITE goal fail` and say why.
- If you need a decision, or something only the user can give, run `$S0LITE goal pause` and ask for it.
- If you are only waiting for something that runs, run `$S0LITE wait <minutes>` and end your turn: you are asked again then.

Until one of these, you are asked again after every turn. A turn without a tool call counts as no progress.
