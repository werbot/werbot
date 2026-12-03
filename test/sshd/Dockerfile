# OpenSSH target of the sshd scenarios (sshd_test.go, build tag sshd). BASE is
# a digest-pinned ubuntu or debian image; the test runs sshd as PID 1 in the
# network namespace of the cluster stand's server1 and copies werbot in.
ARG BASE
FROM ${BASE}
RUN apt-get update \
    && apt-get install -y --no-install-recommends openssh-server openssh-sftp-server openssh-client \
    && rm -rf /var/lib/apt/lists/* \
    && ssh-keygen -A \
    && useradd -m -s /bin/sh alice \
    && useradd -m -s /bin/sh agent \
    && mkdir -p /run/sshd
