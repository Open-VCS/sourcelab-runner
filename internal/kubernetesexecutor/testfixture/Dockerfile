FROM scratch
COPY sourcelab-job-gate /usr/local/bin/sourcelab-job-gate
COPY --chown=65532:65532 --chmod=0600 rootfs-canary /rootfs-canary
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/sourcelab-job-gate"]
