# opamp-roam

GitOps for OpenTelemetry agents that come and go.

A small [OpAMP](https://opentelemetry.io/docs/specs/opamp/) server for phones, car units, laptops and other devices that
are often away. Git holds the configs. The server pulls them, sends each agent its own config when it comes back, and
shows which agent runs which commit.

**In development: there is no release yet.** [DESIGN.md](DESIGN.md) says how it works.
