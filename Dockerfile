# The Deskbridge relay as a container (see cmd/deskbridge-relay and the
# INTERNET section of README.txt). The release workflow builds the program
# first; this only wraps it. Nothing else is in the image but the list of
# certificate authorities the relay needs to fetch its own updates over
# https (it checks each update's signature itself as well).
FROM scratch
COPY dist/deskbridge-relay /deskbridge-relay
COPY dist/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/deskbridge-relay"]
