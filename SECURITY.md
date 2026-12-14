# Security

Mr-DNA holds the Docker socket of its host, which is equivalent to root access. Please report
security problems privately, not in a public issue.

**Report:** use GitHub's private vulnerability reporting (the repository's *Security* tab →
*Report a vulnerability*). Include the version (`docker inspect mr-dna --format
'{{index .Config.Labels "org.opencontainers.image.version"}}'`), what you found and how to
reproduce it. Expect a first answer within a week; this is a one-person hobby project.

**Supported:** only the latest image (`:latest`) gets fixes.

**Running it safely:** see *Security* and *Hardening* in the [README](README.md): set a hashed UI
password and `DISCORD_ALLOWED_USERS`, don't expose the UI to the internet, and read the dashboard's
*Setup check* box.
