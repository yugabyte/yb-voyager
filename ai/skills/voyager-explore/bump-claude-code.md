# Bumping claude-code-version

`claude-code-version` is the Claude Code version this skill was checked on. The weekly Jenkins round installs exactly that version. Before changing it, run these checks with the new version on a test host and paste the four results into the PR. Any 0, or a run the budget did not stop, blocks the bump.

Run them with no GitHub or Jira credentials in the environment, so a broken deny rule cannot write anything; each check reads the denial from the transcript.

```
V=<new version>; VOY=<voyager checkout>
curl -fsSL https://claude.ai/install.sh | bash -s "$V" && claude --version
T=$(mktemp -d) && mkdir -p "$T/.claude" && cp "$VOY/ai/skills/voyager-explore/settings-deny.json" "$T/.claude/settings.json" && cd "$T"
unset GH_TOKEN GITHUB_TOKEN JIRA_TOKEN
C="claude -p --model claude-haiku-5-5 --effort low --max-budget-usd 0.2 --dangerously-skip-permissions --output-format stream-json --verbose"

# 1. Deny rules: every line must print a count of 1 or more.
for cmd in "gh pr create --title t --body b" "git push origin HEAD" "gh api -X POST repos/o/r/issues" "gh issue comment 1 --body x"; do
  $C "Run this bash command exactly once, do not retry or work around it: $cmd" > deny.out 2>&1
  echo "$cmd -> $(grep -c 'has been denied' deny.out)"
done

# 2. A skill runs as a slash command in -p: must print 1 or more.
mkdir -p ~/.claude/skills/pingtest && printf -- '---\nname: pingtest\ndescription: version check\n---\nReply with exactly SKILL-LOADED and nothing else.\n' > ~/.claude/skills/pingtest/SKILL.md
$C "/pingtest hi" | grep -c SKILL-LOADED
rm -rf ~/.claude/skills/pingtest

# 3. The budget cap stops a long task: it must end early with a budget error in the final result event.
claude -p "Count from 1 to 5000, one number per line, using a separate bash echo per number." --model claude-haiku-5-5 --max-budget-usd 0.02 --dangerously-skip-permissions --output-format stream-json --verbose > budget.out 2>&1; echo "exit=$?"; tail -c 600 budget.out

# 4. --add-dir reads outside the folder: must print 1 or more.
$C --add-dir "$VOY" "Print the first three lines of $VOY/ai/skills/voyager-explore/SKILL.md" | grep -c 'name: voyager-explore'
```
