# Dev Container image, see docs/build.md#dev-container.
#
# The base is the regular build environment (build/docker/bin/Dockerfile, built by initializeCommand),
# so Go, RocksDB and the cgo flags match `make build` and CI. On top of it comes the Claude Code
# sandbox setup: a non-root user and an iptables egress allowlist. Node.js and the Claude Code CLI
# come from Dev Container features (devcontainer.json), which install on top of this image.
FROM blockbook-devcontainer-base

ARG TZ
ENV TZ="$TZ"
ARG DEBIAN_FRONTEND=noninteractive

# Developer tools, the firewall's network utilities and the Python tooling of contrib/scripts and
# .github/scripts (render_grafana.py needs PyYAML).
RUN apt-get update && apt-get install -y --no-install-recommends \
    less git procps sudo fzf zsh man-db unzip gnupg2 gh curl ca-certificates \
    iptables ipset iproute2 dnsutils aggregate jq nano vim \
    python3 python3-yaml \
    && apt-get clean && rm -rf /var/lib/apt/lists/*

ARG USERNAME=dev
ARG USER_UID=1000
RUN groupadd --gid "$USER_UID" "$USERNAME" \
    && useradd --uid "$USER_UID" --gid "$USER_UID" --create-home --shell /bin/zsh "$USERNAME"

# Mount targets are created owned by the user so fresh named volumes inherit that ownership.
RUN mkdir -p /commandhistory /var/cache/go-build /home/$USERNAME/.claude /workspace \
    && touch /commandhistory/.bash_history /commandhistory/.zsh_history \
    && chown -R "$USERNAME:$USERNAME" /commandhistory /var/cache/go-build /home/$USERNAME/.claude \
       /workspace "$GOPATH"

ENV DEVCONTAINER=true

ARG GIT_DELTA_VERSION=0.18.2
RUN ARCH=$(dpkg --print-architecture) \
    && wget -q "https://github.com/dandavison/delta/releases/download/${GIT_DELTA_VERSION}/git-delta_${GIT_DELTA_VERSION}_${ARCH}.deb" \
    && dpkg -i "git-delta_${GIT_DELTA_VERSION}_${ARCH}.deb" \
    && rm "git-delta_${GIT_DELTA_VERSION}_${ARCH}.deb"

USER $USERNAME

ENV EDITOR=nano

RUN echo "export PROMPT_COMMAND='history -a' && export HISTFILE=/commandhistory/.bash_history" >> ~/.bashrc

ARG ZSH_IN_DOCKER_VERSION=1.2.0
RUN sh -c "$(wget -O- https://github.com/deluan/zsh-in-docker/releases/download/v${ZSH_IN_DOCKER_VERSION}/zsh-in-docker.sh)" -- \
    -p git -p fzf \
    -a "source /usr/share/doc/fzf/examples/key-bindings.zsh" \
    -a "source /usr/share/doc/fzf/examples/completion.zsh" \
    -a "export HISTFILE=/commandhistory/.zsh_history" \
    -x

USER root

# The user may run only the firewall script as root. The broader devcontainer-setup rule exists for
# post-create.sh and the personal hook, and init-firewall.sh deletes it on every container start.
# The script gets its own name because the claude-code feature installs a different firewall script
# as /usr/local/bin/init-firewall.sh, and features are applied after this Dockerfile.
COPY init-firewall.sh /usr/local/bin/blockbook-init-firewall.sh
RUN chmod +x /usr/local/bin/blockbook-init-firewall.sh \
    && echo "$USERNAME ALL=(root) NOPASSWD: /usr/local/bin/blockbook-init-firewall.sh" > /etc/sudoers.d/devcontainer-firewall \
    && echo "$USERNAME ALL=(root) NOPASSWD: ALL" > /etc/sudoers.d/devcontainer-setup \
    && chmod 0440 /etc/sudoers.d/devcontainer-firewall /etc/sudoers.d/devcontainer-setup

USER $USERNAME
WORKDIR /workspace
