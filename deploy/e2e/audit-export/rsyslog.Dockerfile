# rsyslog with the GnuTLS stream driver for the audit export e2e stand.
FROM alpine:3.22.5@sha256:14358309a308569c32bdc37e2e0e9694be33a9d99e68afb0f5ff33cc1f695dce
RUN apk add --no-cache rsyslog rsyslog-tls
ENTRYPOINT ["rsyslogd", "-n", "-f", "/etc/rsyslog.conf"]
