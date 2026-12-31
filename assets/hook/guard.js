// Refuses a job of a pull request, or of a workflow_run, that comes from another repository:
// a fork's code has no place on this Mac. GitHub doesn't run forks' pull requests in a private
// repository unless its settings allow it; this holds even then. Also refuses a job whose event
// can't be read, since nothing then says where it comes from. Run by the job-started hook, with
// the runner's own Node, before any step of the job.
const fs = require('fs');

function refuse(why) {
  const text = `Paddock refused this job: ${why}. Paddock runs only jobs of the repository's own branches. Run it on GitHub's runners (runs-on: ubuntu-latest) instead.`;
  console.log(`::error title=Paddock::${text}`);
  try { fs.appendFileSync(process.env.GITHUB_STEP_SUMMARY, `> [!CAUTION]\n> ${text}\n`); } catch {}
  process.exit(1);
}

let event;
try {
  event = JSON.parse(fs.readFileSync(process.env.GITHUB_EVENT_PATH, 'utf8'));
} catch {}
const name = process.env.GITHUB_EVENT_NAME, home = process.env.GITHUB_REPOSITORY_ID;
if (event === null || typeof event !== 'object' || !name || !home) refuse('its event can\'t be read');

// from is the repository the code comes from; GitHub gives none once a fork is deleted.
function check(what, from) {
  if (!from) refuse(`${what} comes from a repository that no longer exists, or that the event does not name`);
  if (String(from.id) !== home) refuse(`${what} comes from another repository (${from.full_name})`);
}
if (event.pull_request || name.startsWith('pull_request')) check('its pull request', event.pull_request?.head?.repo);
if (event.workflow_run || name === 'workflow_run') check('the workflow run that started it', event.workflow_run?.head_repository);
