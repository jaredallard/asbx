# Ubuntu's OpenSSH is too old for ML-DSA (ssh-mldsa44-ed25519) keys,
# which OpenSSH enables by default since 10.6p1. We build OpenSSH from
# source to support them.
FROM --platform=$BUILDPLATFORM ubuntu:resolute AS openssh

SHELL [ "/usr/bin/env", "bash", "-c" ]

# The openssh/openssh-portable tag to build, (e.g., V_10_6_P2 is 10.6p2).
ARG OPENSSH_TAG=V_10_7_P2
ARG OPENSSH_RELEASE_KEY=7168B983815A5EEF59A4ADFD2A3F414E736060BA

ARG TARGETARCH
RUN <<EOF
	set -euo pipefail

	# triplet prints the GNU triplet of a Debian architecture.
	triplet() {
		case "$1" in
		amd64) echo x86_64-linux-gnu ;;
		arm64) echo aarch64-linux-gnu ;;
		*)
			echo "unsupported architecture: $1" >&2
			return 1
			;;
		esac
	}

	build_arch=$(dpkg --print-architecture)
	build=$(triplet "$build_arch")
	host=$(triplet "$TARGETARCH")

	toolchain=build-essential
	if [[ $TARGETARCH != "$build_arch" ]]; then
		dpkg --add-architecture "$TARGETARCH"
		toolchain="crossbuild-essential-$TARGETARCH"
	fi

	apt-get update
	apt-get install -y --no-install-recommends ca-certificates curl gnupg make \
		"$toolchain" "libssl-dev:$TARGETARCH" "zlib1g-dev:$TARGETARCH"

	version="${OPENSSH_TAG#V_}"
	version="${version/_P/p}"
	version="${version//_/.}"

	cd "$(mktemp -d)"
	base=https://cdn.openbsd.org/pub/OpenBSD/OpenSSH
	curl -fsSLO "$base/RELEASE_KEY.asc"
	curl -fsSLO "$base/portable/openssh-$version.tar.gz"
	curl -fsSLO "$base/portable/openssh-$version.tar.gz.asc"

	export GNUPGHOME="$PWD/gnupg"
	install -d -m 0700 "$GNUPGHOME"
	gpg --batch --import RELEASE_KEY.asc
	gpg --batch --export "$OPENSSH_RELEASE_KEY" >trusted.gpg
	gpgv --keyring ./trusted.gpg "openssh-$version.tar.gz.asc" "openssh-$version.tar.gz"

	# The top-level directory doesn't always match the version (10.7p2
	# ships as openssh-10.7p1), so don't depend on its name.
	mkdir src
	tar xzf "openssh-$version.tar.gz" -C src --strip-components=1
	cd src

	./configure --build="$build" --host="$host" \
		--prefix=/usr/local --sysconfdir=/etc/ssh --disable-strip
	make -j"$(nproc)"
	make install-nokeys DESTDIR=/out

	# Only the client tools are used, drop the server, man pages, and
	# ssh-keysign.
	rm -rf /out/usr/local/sbin /out/usr/local/share/man /out/var \
		/out/usr/local/libexec/{sshd-*,sftp-server,ssh-keysign} \
		/out/etc/ssh/{sshd_config,moduli}
	"$host-strip" /out/usr/local/bin/* /out/usr/local/libexec/*
EOF

# Downloads everything the image fetches over HTTPS using the native
# arch. Speeds up builds a bit + fixes an issue w/ QEMU (sometimes)
# failing.
FROM --platform=$BUILDPLATFORM ubuntu:resolute AS downloads

SHELL [ "/usr/bin/env", "bash", "-c" ]

# The key mise.jdx.dev/deb is signed with, as extrepo pinned it.
ARG MISE_KEY_FINGERPRINT=24853EC9F655CE80B48E6C3A8B81C9D17413A06D

ARG TARGETARCH
RUN <<EOF
	set -euo pipefail

	apt-get update
	apt-get install -y --no-install-recommends ca-certificates curl gnupg

	# mise's apt repository, /out is copied into the image.
	export GNUPGHOME="$(mktemp -d)"
	curl -fsSL https://mise.jdx.dev/gpg-key.pub | gpg --batch --import
	install -d /out/etc/apt/keyrings /out/etc/apt/sources.list.d
	gpg --batch --armor --export "$MISE_KEY_FINGERPRINT" >/out/etc/apt/keyrings/mise.asc
	if [[ ! -s /out/etc/apt/keyrings/mise.asc ]]; then
		echo "mise's key isn't $MISE_KEY_FINGERPRINT" >&2
		exit 1
	fi
	printf '%s\n' \
		'Types: deb' \
		'URIs: https://mise.jdx.dev/deb' \
		'Suites: stable' \
		'Components: main' \
		'Signed-By: /etc/apt/keyrings/mise.asc' \
		>/out/etc/apt/sources.list.d/mise.sources
	cp -R /out/etc/apt/. /etc/apt/

	# mise for $TARGETARCH, from only mise's repository. /debs is
	# bind-mounted into the image's stage to install from.
	install -d /debs
	cd /debs
	apt_opts=(
		-o Dir::Etc::SourceList=/dev/null
		-o Dir::Etc::SourceParts=/out/etc/apt/sources.list.d
		-o "APT::Architecture=$TARGETARCH"
		-o "APT::Architectures::=$TARGETARCH"
	)
	apt-get "${apt_opts[@]}" update
	apt-get "${apt_opts[@]}" download mise
	mv mise_*.deb mise.deb

	# Google Chrome, for agents to use for browser based testing.
	curl -fsSLo google-chrome.deb \
		"https://dl.google.com/linux/direct/google-chrome-stable_current_$TARGETARCH.deb"
EOF

FROM ubuntu:resolute

SHELL [ "/usr/bin/env", "bash", "-c" ]

# Install mise. Its apt repository is added at the end, see downloads.
RUN --mount=type=bind,from=downloads,source=/debs,target=/tmp/debs <<EOF
	set -euo pipefail

	apt-get update
	apt-get install -y --no-install-recommends software-properties-common \
		/tmp/debs/mise.deb
EOF

# Install system packages
RUN <<EOF
	set -euo pipefail

	# ca-certificates' update-ca-certificates adds the CA asbx serves
	# network_path_allowlist hosts with.
	apt-get install -y sudo jq curl wget net-tools dnsutils git build-essential \
		zip unzip 7zip ca-certificates

	# git recommends Ubuntu's OpenSSH, ours (below) replaces it.
	apt-get purge -y openssh-client
EOF

COPY --from=openssh /out/ /

# Where Podman keeps its runtime state and API socket.
ENV XDG_RUNTIME_DIR=/run/user/1000

# Install rootless Podman, for podman_enabled. newuidmap and newgidmap
# get file capabilities rather than setuid root. As root, writing a user
# namespace's ID maps needs CAP_SYS_ADMIN, which the container doesn't
# have.
RUN <<EOF
	set -euo pipefail

	apt-get install -y --no-install-recommends podman podman-docker uidmap passt libcap2-bin

	# Silences podman-docker's notice on every docker command.
	touch /etc/containers/nodocker

	chmod u-s /usr/bin/newuidmap /usr/bin/newgidmap
	setcap cap_setuid=ep /usr/bin/newuidmap
	setcap cap_setgid=ep /usr/bin/newgidmap

	# Every ID below 65536 but ubuntu's own, so they fit in rootless
	# Docker's user namespace.
	printf 'ubuntu:1:999\nubuntu:1001:64535\n' | tee /etc/subuid >/etc/subgid

	# podman-docker links /var/run/docker.sock to rootful Podman's
	# socket, which never exists here; use rootless Podman's instead, for
	# tools that ignore DOCKER_HOST.
	ln -sfn "$XDG_RUNTIME_DIR/podman/podman.sock" /var/run/docker.sock
EOF

COPY rootfs/containers.conf /etc/containers/containers.conf

# Stands in for podman and docker when podman_enabled is off, so the
# agent is told how to turn it on rather than seeing Podman fail. docker
# needs its own, podman-docker's runs /usr/bin/podman.
COPY --chmod=0755 rootfs/podman-disabled.sh /opt/asbx/podman-disabled/podman
RUN ln -s podman /opt/asbx/podman-disabled/docker

# Install Google Chrome for agents to use for browser based testing.
RUN --mount=type=bind,from=downloads,source=/debs,target=/tmp/debs \
	apt-get install -y /tmp/debs/google-chrome.deb

# mise's apt repository
COPY --from=downloads /out/ /

# Assign the existing ubuntu user to the sudoers
RUN <<EOF
	set -euo pipefail

	echo "ubuntu ALL=(ALL) NOPASSWD:ALL" >/etc/sudoers.d/user
	chmod 0440 /etc/sudoers.d/user
EOF


# The image only ships the C locales; use the UTF-8 one so the terminal
# renders non-ASCII output.
ENV LANG=C.UTF-8

# Use the host's gitconfig (mounted read-only by asbx), overriding the parts
# that only work on the macOS host: credentials come from fj instead of the
# keychain, and SSH signing goes through the forwarded agent.
COPY rootfs/gitconfig /etc/gitconfig

COPY --chmod=0755 rootfs/entrypoint.sh /opt/asbx/entrypoint.sh

ARG TARGETPLATFORM
COPY --chmod=0755 $TARGETPLATFORM/asbx-op /usr/local/bin/asbx-op
RUN <<EOF
	set -euo pipefail

	ln -s asbx-op /usr/local/bin/op
	install -d -o ubuntu -g ubuntu /run/asbx
EOF

# Stands in for the clipboard tools, which can't reach a display here,
# and forwards them to the host's clipboard when clipboard is enabled.
COPY --chmod=0755 $TARGETPLATFORM/asbx-clip /usr/local/bin/asbx-clip
RUN <<EOF
	set -euo pipefail

	for tool in wl-copy wl-paste xclip xsel pbcopy pbpaste; do
		ln -s asbx-clip "/usr/local/bin/$tool"
	done
EOF

COPY --chmod=0755 $TARGETPLATFORM/asbx-open /usr/local/bin/asbx-open
RUN ln -s asbx-open /usr/local/bin/xdg-open
ENV BROWSER=xdg-open

# Connects the container to what network_allowlist allows, through the
# host, when it's set; the container has no network of its own then.
# ssh goes through it with a ProxyCommand, only when it's set.
COPY --chmod=0755 $TARGETPLATFORM/asbx-net /usr/local/bin/asbx-net
COPY rootfs/ssh_config /etc/ssh/ssh_config

USER ubuntu
WORKDIR /home/ubuntu

# Ensure perms + dirs are created and exist. We pre-create some dirs so
# that the bind mount doesn't mess up permissions.
RUN <<EOF
	set -euo pipefail

	mkdir -p /home/ubuntu/{.claude/projects,.codex,.cache/mise,.local/share/mise,.local/state/mise,.local/share/containers}
	sudo chown -R 1000:1000 /home/ubuntu
	sudo install -d -o ubuntu -g ubuntu -m 0700 "$XDG_RUNTIME_DIR"
EOF

COPY --chown=1000:1000 rootfs/mise.toml /home/ubuntu/.config/mise/config.toml
COPY --chown=1000:1000 rootfs/mise.lock /home/ubuntu/.config/mise/mise.lock
