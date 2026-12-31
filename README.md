# opamp-roam

GitOps for OpenTelemetry agents that come and go.

A small [OpAMP](https://opentelemetry.io/docs/specs/opamp/) server for phones, car units, laptops and other devices that
are often away. Git holds the configs. The server pulls them, sends each agent its own config when it comes back, and
shows which agent runs which commit.

- **One program, no database, no web page.** It needs only `git` (2.32 or newer).
- **Being away is normal.** An agent that was offline for days gets the newest config, not all the ones in between.
- **Settings in layers:** for all agents of a type, for a group, for one agent. JSON and YAML files are merged, any other
  file is sent as it is.
- **An allow list** in the server config says what a commit may set. A commit with anything else is refused as a whole,
  and the last good one stays in use.
- **You see the state:** a table, JSON, Prometheus metrics, and GitHub deployments if you like.

It was made for the [Android OTel device agent](https://github.com/code6x/android-otel-device-agent), and works with
any agent that accepts remote config over OpAMP. For servers that Ansible or Kubernetes manages already, you do not need
it.

[DESIGN.md](DESIGN.md) has all rules in detail.

## Try it

A folder with a config for one phone:

```sh
mkdir -p demo/configs/android/base demo/tokens demo/state
echo '{"collectors": {"battery": {"interval": 60}}}' > demo/configs/android/base/config.json
openssl rand -hex 32 > demo/tokens/phone-a
cat > demo/server.yaml <<EOF
version: 1
listen: 127.0.0.1:4320
status_listen: 127.0.0.1:4321
state_dir: $PWD/demo/state
tokens_dir: $PWD/demo/tokens
source: {folder: $PWD/demo/configs}
profiles:
  android:
    files:
      - {file: config.json, key: "", type: application/json, merge: true, allow: [collectors.*.interval]}
agents:
  phone-a: {profile: android}
EOF
opamp-roam check --config demo/server.yaml --dir demo/configs
opamp-roam serve --config demo/server.yaml
```

The agent connects to `ws://127.0.0.1:4320/v1/opamp` (or `http://`) with the header `Authorization: Bearer TOKEN`, or
with Basic login: the name of the agent and its token. In another terminal:

```sh
opamp-roam status
```

## Use it

1. **A git repo** for the configs, with this layout. Later wins: `base`, then the groups in their order, then the agent.

   ```text
   configs/PROFILE/base/config.json
   configs/PROFILE/groups/GROUP/config.json
   configs/PROFILE/agents/AGENT/config.json
   ```

2. **The server config**, from the example in [DESIGN.md](DESIGN.md#server-config). Keep it out of the repo of the
   configs: it holds the allow list. Give the server a key or a token that can only read that one repo.
3. **TLS.** Set `tls`, or put a proxy in front. The path needs WebSocket upgrades, and a proxy must not close a quiet
   connection before 60 seconds: the server sends a ping every 45. On the internet, use a proxy that also limits the
   requests.
4. **Keep `status_listen` private.** It has no login.
5. **Run it** as a user of its own that can read the tokens and the key, for example with systemd:

   ```ini
   [Service]
   ExecStart=/usr/local/bin/opamp-roam serve --config /etc/opamp-roam/server.yaml
   User=opamp-roam
   StateDirectory=opamp-roam
   Environment=GOMEMLIMIT=200MiB
   MemoryMax=256M
   Restart=on-failure
   ```

### Check a pull request

`check` needs no login and no network. `diff` shows what changes for which agent:

```sh
opamp-roam check --config server.yaml --dir configs
opamp-roam diff --config server.yaml --old main/configs --new configs --markdown
```

### See the state on GitHub

With `sinks.github`, each agent is an environment of the repo, and each new config of an agent is a deployment: `queued`
while the agent is away, `success` when it runs the config and is healthy, `failure` when it refused it. The token needs
only "Deployments: read and write" for that repo. The repo must have no workflow that runs on deployments.

## Phones on battery

An open WebSocket and frequent polls keep the radio busy. Let a phone use `https://` and poll seldom, best together with
the data it sends anyway. For the Android OTel device agent that is `opamp.poll_interval`.

## License

[Apache-2.0](LICENSE)
