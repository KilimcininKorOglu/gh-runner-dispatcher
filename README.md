# gh-runner-dispatcher

Runs GitHub Actions jobs on your own Linux host without keeping idle runners.

When a job asks for one of the configured labels, GitHub sends a `workflow_job` webhook. The dispatcher registers a just-in-time runner for that job, starts it in a fresh Docker container, and removes the container and the runner registration when the job ends. While no job runs, only the dispatcher process is left.

## How it works

1. A GitHub App delivers `workflow_job` webhooks for every repository it is installed on. The dispatcher verifies the `X-Hub-Signature-256` HMAC and accepts only `queued` jobs of the configured owners whose `runs-on` is exactly one configured label.
2. A job waits for one of `max_jobs` slots. Before it starts, the dispatcher checks that the job is still queued and that its run does not come from a fork; a pull request from a fork never gets a runner on this host.
3. The dispatcher calls `POST /repos/{owner}/{repo}/actions/runners/generate-jitconfig`, hardlinks the runner in `runner_dist` into a job directory, and runs it with `docker run` in the image mapped to the label.
4. The job directory is bind-mounted at the same path in the container, and the Docker socket is mounted too, so `container:` jobs, service containers and Docker actions work: the daemon resolves the runner's paths on the host.
5. When the container exits, the runner registration and the job directory are deleted. A runner that gets no job within `idle_timeout` is stopped.
6. Every `reconcile_interval` the dispatcher lists queued jobs of the installed repositories, so a lost webhook only delays a job.

## Security

- Jobs can reach the host's Docker daemon, which is root-equivalent. Run only code you trust: the fork check keeps pull requests from forks away, but any collaborator with write access can run code here.
- The webhook endpoint rejects unsigned deliveries and bodies over 1 MB.
- `/setup` registers the GitHub App once. It needs `setup_token`, and it closes as soon as an app exists. The app is accepted only when its owner is in `owners`.

## Setup

1. Extract the official `actions-runner-linux-x64` release into `runner_dist` and run its `bin/installdependencies.sh` once.
2. Copy `deploy/config.example.json` to `/etc/gh-runner-dispatcher/config.json` and fill it in. Every key can also be set by an environment variable of the same name in upper case (`PUBLIC_URL`, `MAX_JOBS`, `IMAGES=label=image,label=image`, ...).
3. Install the binary (`make build-linux`) and `deploy/gh-runner-dispatcher.service`, then start the service.
4. Publish `listen` at `public_url` over HTTPS, for example with a Cloudflare Tunnel.
5. Open `<public_url>/setup?token=<setup_token>`, press **Create GitHub App**, then install the app on the repositories.
6. In a workflow, use `runs-on: gh-runner` (or another configured label).

## Development

```sh
make test   # go test -count=1 -race ./...
make vet
make lint   # golangci-lint with gocyclo limit 10
```

## License

MIT
