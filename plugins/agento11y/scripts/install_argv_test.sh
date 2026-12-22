#!/bin/sh
# Security regression for plugins/agento11y/scripts/install.sh.
#
# The published installer accepts GITHUB_TOKEN (see the environment note at
# the top of install.sh) and, when VERSION is unset, main calls detect_os
# and then get_latest_version. That function pages the GitHub releases API
# and, when the variable is set, passes it to curl on the command line.
#
# Process arguments are world-readable on Linux. A different local account
# must not be able to recover the credential from any child process while
# the installer looks up a release and downloads it. dash executes external
# commands through libc execve, and this test records those arguments as
# well as the live /proc/<pid>/cmdline visible to another uid. The value may
# still be passed to curl, but not as an argument (a curl config or a header
# file is fine, as is omitting the credential). This test fails while the
# value is visible in a child argument vector.
#
# Usage:
#   plugins/agento11y/scripts/install_argv_test.sh
#
# The script re-executes itself in a network namespace so the lookup cannot
# leave this machine. It needs sudo for that namespace, gcc, openssl, and
# python3. It runs the installer as uid 1000 and reads process arguments as
# uid 65534 (nobody).

set -eu

script_dir=$(CDPATH= cd -- "$(dirname "$0")" && pwd)
script_path="$script_dir/$(basename "$0")"

if [ "${INSTALL_ARGV_TEST_NETNS:-}" != 1 ]; then
    exec sudo -n unshare --net env INSTALL_ARGV_TEST_NETNS=1 "$script_path"
fi

python3 - "$script_dir" << 'PY'
import hashlib
import http.server
import os
import socket
import shutil
import ssl
import struct
import subprocess
import sys
import tarfile
import tempfile
import threading
import time
import urllib.parse

SCRIPT_DIR = sys.argv[1]
INSTALL_SH = os.path.join(SCRIPT_DIR, "install.sh")
PLACEHOLDER = "installer-argv-test-token"
VERSION = "0.0.0-argvtest"
TAG = "plugins/agento11y/v" + VERSION
OTHER_UID = "65534"
VICTIM_UID = "1000"
VICTIM_GID = "1000"

REDIRECT_C = r"""
#define _GNU_SOURCE
#include <dlfcn.h>
#include <fcntl.h>
#include <netdb.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
#include <arpa/inet.h>
#include <sys/socket.h>
#include <netinet/in.h>

static void log_exec_args(char *const argv[]) {
    const char *path;
    int fd;
    int i;
    if (argv == NULL)
        return;
    path = getenv("INSTALL_ARGV_TEST_LOG");
    if (path == NULL || path[0] == '\0')
        return;
    fd = open(path, O_WRONLY | O_CREAT | O_APPEND, 0600);
    if (fd < 0)
        return;
    for (i = 0; argv[i] != NULL; i++) {
        size_t len = strlen(argv[i]);
        if (write(fd, argv[i], len) < 0)
            break;
        if (write(fd, "\0", 1) < 0)
            break;
    }
    if (write(fd, "\n", 1) < 0) {
        /* The record separator is best-effort; the arguments are already logged. */
    }
    close(fd);
}

int execve(const char *pathname, char *const argv[], char *const envp[]) {
    static int (*real_execve)(const char *, char *const[], char *const[]) = NULL;
    if (real_execve == NULL) {
        real_execve = (int (*)(const char *, char *const[], char *const[]))dlsym(RTLD_NEXT, "execve");
    }
    /* dash resolves commands through libc execve. Record argv only. */
    log_exec_args(argv);
    return real_execve(pathname, argv, envp);
}

static int redirected_port(void) {
    const char *env = getenv("INSTALL_ARGV_TEST_PORT");
    if (env == NULL || env[0] == '\0')
        return -1;
    return atoi(env);
}

static int redirect_host(const char *node) {
    return node != NULL &&
        (strcmp(node, "api.github.com") == 0 || strcmp(node, "github.com") == 0);
}

int getaddrinfo(const char *node, const char *service,
                const struct addrinfo *hints, struct addrinfo **res) {
    static int (*real_getaddrinfo)(const char *, const char *,
                                   const struct addrinfo *,
                                   struct addrinfo **) = NULL;
    if (real_getaddrinfo == NULL) {
        real_getaddrinfo = (int (*)(const char *, const char *,
                                    const struct addrinfo *,
                                    struct addrinfo **))dlsym(RTLD_NEXT, "getaddrinfo");
    }
    if (redirect_host(node))
        return real_getaddrinfo("127.0.0.1", service, hints, res);
    return real_getaddrinfo(node, service, hints, res);
}

int connect(int sockfd, const struct sockaddr *addr, socklen_t addrlen) {
    static int (*real_connect)(int, const struct sockaddr *, socklen_t) = NULL;
    int port = redirected_port();
    if (real_connect == NULL) {
        real_connect = (int (*)(int, const struct sockaddr *, socklen_t))dlsym(RTLD_NEXT, "connect");
    }
    if (port > 0 && addr != NULL && addr->sa_family == AF_INET &&
        addrlen >= (socklen_t)sizeof(struct sockaddr_in)) {
        const struct sockaddr_in *in = (const struct sockaddr_in *)addr;
        if (in->sin_addr.s_addr == htonl(0x7f000001) && ntohs(in->sin_port) == 443) {
            struct sockaddr_in rewritten = *in;
            rewritten.sin_port = htons((unsigned short)port);
            return real_connect(sockfd, (struct sockaddr *)&rewritten, sizeof(rewritten));
        }
    }
    return real_connect(sockfd, addr, addrlen);
}
"""


def redact(text):
    if isinstance(text, bytes):
        text = text.decode("utf-8", "replace")
    return text.replace(PLACEHOLDER, "[redacted]")


def bring_up_loopback():
    # New network namespaces start with lo down. Bring it up without iproute2.
    sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    ifr_name = b"lo\x00" + b"\x00" * 13
    SIOCGIFFLAGS = 0x8913
    SIOCSIFFLAGS = 0x8914
    IFF_UP = 0x1
    buf = ifr_name + struct.pack("H", 0) + b"\x00" * 22
    out = fcntl_ioctl(sock, SIOCGIFFLAGS, buf)
    flags = struct.unpack_from("H", out, 16)[0]
    buf = ifr_name + struct.pack("H", flags | IFF_UP) + b"\x00" * 22
    fcntl_ioctl(sock, SIOCSIFFLAGS, buf)
    sock.close()


def fcntl_ioctl(sock, request, buf):
    import fcntl
    return fcntl.ioctl(sock, request, buf)


def build_archive(directory):
    binary_path = os.path.join(directory, "agento11y")
    with open(binary_path, "w", encoding="utf-8") as fh:
        fh.write("#!/bin/sh\n")
        fh.write('if [ "${1:-}" = "--version" ]; then\n')
        fh.write("  printf '%s\\n' 'agento11y argv-test'\n")
        fh.write("fi\n")
        fh.write("exit 0\n")
    os.chmod(binary_path, 0o755)
    archive_path = os.path.join(directory, "archive.tar.gz")
    with tarfile.open(archive_path, "w:gz") as tar:
        info = tar.gettarinfo(binary_path, arcname="agento11y")
        info.mode = 0o755
        info.uid = 0
        info.gid = 0
        with open(binary_path, "rb") as fh:
            tar.addfile(info, fh)
    with open(archive_path, "rb") as fh:
        archive = fh.read()
    digest = hashlib.sha256(archive).hexdigest()
    lines = []
    for sysname in ("linux", "darwin"):
        for machine in ("amd64", "arm64"):
            name = "agento11y_%s_%s_%s.tar.gz" % (VERSION, sysname, machine)
            lines.append("%s  %s\n" % (digest, name))
    return archive, "".join(lines).encode("ascii")


class ReleaseServer(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    archive = b""
    checksums = b""
    requests = []
    gate = None

    def log_message(self, fmt, *args):
        return

    def _body_for(self, path, query):
        if path.rstrip("/") == "/repos/grafana/agento11y/releases":
            page = query.get("page", ["1"])[0]
            if page == "1":
                # A page of unrelated releases forces the installer to request
                # the next page with the same header construction.
                body = b'[{"tag_name":"plugins/other/v1.0.0"}]'
            else:
                body = ('[{"tag_name":"%s"}]' % TAG).encode("ascii")
            return 200, body
        if path.endswith(".tar.gz"):
            return 200, self.archive
        if path.endswith("_checksums.txt"):
            return 200, self.checksums
        return 404, b""

    def do_GET(self):
        parsed = urllib.parse.urlsplit(self.path)
        query = urllib.parse.parse_qs(parsed.query)
        self.requests.append(parsed.path)
        if self.gate is not None:
            self.gate.begin_request()
        status, body = self._body_for(parsed.path, query)
        observed = True
        if self.gate is not None:
            observed = self.gate.wait_for_capture()
        if not observed:
            self.requests.append(parsed.path + "#unobserved")
        self.send_response(status)
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Content-Type", "application/octet-stream")
        self.send_header("Connection", "close")
        self.end_headers()
        if body:
            self.wfile.write(body)


class ObserveGate:
    def __init__(self):
        self.cv = threading.Condition()
        self.waiting = 0
        self.captured = 0

    def begin_request(self):
        with self.cv:
            self.waiting += 1
            self.cv.notify_all()

    def wait_for_capture(self):
        with self.cv:
            target = self.waiting
            deadline = time.monotonic() + 5
            while self.captured < target:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    return False
                self.cv.wait(remaining)
            return True

    def note_client(self):
        with self.cv:
            self.captured += 1
            self.cv.notify_all()


def descendants(root):
    children = {}
    for name in os.listdir("/proc"):
        if not name.isdigit():
            continue
        pid = int(name)
        try:
            with open("/proc/%d/stat" % pid, "r", encoding="utf-8") as fh:
                stat_line = fh.read()
        except (FileNotFoundError, ProcessLookupError, OSError):
            continue
        close = stat_line.rfind(")")
        if close < 0:
            continue
        fields = stat_line[close + 2 :].split()
        if len(fields) < 2:
            continue
        ppid = int(fields[1])
        children.setdefault(ppid, []).append(pid)
    found = []
    stack = [root]
    while stack:
        pid = stack.pop()
        for child in children.get(pid, []):
            found.append(child)
            stack.append(child)
    return found


def run_as_other(argv):
    return subprocess.run(
        [
            "setpriv",
            "--reuid=%s" % OTHER_UID,
            "--regid=%s" % OTHER_UID,
            "--clear-groups",
            "--inh-caps=-all",
            "--",
            *argv,
        ],
        capture_output=True,
    )


def argv0(cmdline):
    raw = cmdline.split(b"\0", 1)[0]
    return os.path.basename(raw.decode("utf-8", "replace"))


def format_argv(cmdline):
    parts = [part.decode("utf-8", "replace") for part in cmdline.split(b"\0") if part]
    return redact(" ".join(parts))


def main():
    if not os.path.isfile(INSTALL_SH):
        print("missing installer: %s" % INSTALL_SH, file=sys.stderr)
        return 2
    if sys.platform != "linux":
        print("this test reads /proc and must run on Linux", file=sys.stderr)
        return 2

    identity = run_as_other(["id", "-u"])
    if identity.returncode != 0 or identity.stdout.strip() != OTHER_UID.encode():
        print("could not run commands as uid %s" % OTHER_UID, file=sys.stderr)
        print(redact(identity.stderr), file=sys.stderr)
        return 2

    os.chdir("/tmp")
    bring_up_loopback()
    work = tempfile.mkdtemp(prefix="install-argv-test-")
    os.chmod(work, 0o755)
    home = os.path.join(work, "home")
    install_dir = os.path.join(work, "bin")
    os.mkdir(home)
    os.mkdir(install_dir)
    for path in (work, home, install_dir):
        os.chown(path, int(VICTIM_UID), int(VICTIM_GID))

    source = os.path.join(work, "redirect.c")
    library = os.path.join(work, "redirect.so")
    with open(source, "w", encoding="utf-8") as fh:
        fh.write(REDIRECT_C)
    compiled = subprocess.run(
        ["gcc", "-shared", "-fPIC", "-O2", "-o", library, source, "-ldl"],
        capture_output=True,
        text=True,
    )
    if compiled.returncode != 0:
        print(compiled.stderr, file=sys.stderr)
        return 2
    os.chmod(library, 0o755)

    cert = os.path.join(work, "cert.pem")
    key = os.path.join(work, "key.pem")
    issued = subprocess.run(
        [
            "openssl", "req", "-x509", "-newkey", "rsa:2048", "-sha256",
            "-keyout", key, "-out", cert, "-days", "1", "-nodes",
            "-subj", "/CN=api.github.com",
            "-addext", "subjectAltName=DNS:api.github.com,DNS:github.com",
        ],
        capture_output=True,
        text=True,
    )
    if issued.returncode != 0:
        print(issued.stderr, file=sys.stderr)
        return 2
    os.chmod(cert, 0o644)
    os.chmod(key, 0o600)

    exec_log_path = os.path.join(work, "execve.log")
    open(exec_log_path, "ab").close()
    os.chown(exec_log_path, int(VICTIM_UID), int(VICTIM_GID))
    os.chmod(exec_log_path, 0o600)

    archive, checksums = build_archive(work)
    ReleaseServer.archive = archive
    ReleaseServer.checksums = checksums
    gate = ObserveGate()
    ReleaseServer.gate = gate
    ReleaseServer.requests = []

    httpd = http.server.ThreadingHTTPServer(("127.0.0.1", 0), ReleaseServer)
    port = httpd.server_address[1]
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.minimum_version = ssl.TLSVersion.TLSv1_2
    context.load_cert_chain(cert, key)
    httpd.socket = context.wrap_socket(httpd.socket, server_side=True)
    thread = threading.Thread(target=httpd.serve_forever, daemon=True)
    thread.start()

    env = {
        "PATH": "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
        "HOME": home,
        "TMPDIR": "/tmp",
        "CURL_HOME": home,
        "XDG_CONFIG_HOME": home,
        "GITHUB_TOKEN": PLACEHOLDER,
        "INSTALL_DIR": install_dir,
        "LD_PRELOAD": library,
        "INSTALL_ARGV_TEST_PORT": str(port),
        "INSTALL_ARGV_TEST_LOG": exec_log_path,
        "CURL_CA_BUNDLE": cert,
        "SSL_CERT_FILE": cert,
        "LANG": "C",
        "LC_ALL": "C",
    }
    # VERSION must be unset so main takes the release-lookup path.
    installer = subprocess.Popen(
        [
            "setpriv",
            "--reuid=%s" % VICTIM_UID,
            "--regid=%s" % VICTIM_GID,
            "--init-groups",
            "--inh-caps=-all",
            "--",
            INSTALL_SH,
        ],
        env=env,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        start_new_session=True,
    )

    snapshots = []
    captured_pids = set()
    client_uids = set()
    environ_denied = False
    environ_checked = False
    stop = time.monotonic() + 60
    while True:
        for pid in descendants(installer.pid):
            cmdline_path = "/proc/%d/cmdline" % pid
            read = run_as_other(["cat", cmdline_path])
            if read.returncode != 0:
                continue
            cmdline = read.stdout
            if not cmdline:
                continue
            previous = next((item for item in reversed(snapshots) if item[0] == pid), None)
            if previous is not None and previous[1] == cmdline:
                continue
            snapshots.append((pid, cmdline))
            if not environ_checked:
                environ_checked = True
                environ = run_as_other(["cat", "/proc/%d/environ" % pid])
                environ_denied = environ.returncode != 0
            if pid not in captured_pids and argv0(cmdline) == "curl":
                captured_pids.add(pid)
                try:
                    with open("/proc/%d/status" % pid, encoding="utf-8") as status:
                        for line in status:
                            if line.startswith("Uid:"):
                                client_uids.add(line.split()[1])
                except (FileNotFoundError, ProcessLookupError, OSError):
                    pass
                gate.note_client()
        if installer.poll() is not None:
            break
        if time.monotonic() > stop:
            os.killpg(installer.pid, 9)
            break
        time.sleep(0.01)

    stdout, stderr = installer.communicate(timeout=5)
    httpd.shutdown()
    with open(exec_log_path, "rb") as fh:
        exec_log = fh.read()
    shutil.rmtree(work, ignore_errors=True)

    release_requests = [
        path for path in ReleaseServer.requests
        if path.split("#", 1)[0].rstrip("/").endswith("/repos/grafana/agento11y/releases")
        or "/repos/grafana/agento11y/releases?" in path
    ]
    leaked = [(pid, cmdline) for pid, cmdline in snapshots if PLACEHOLDER.encode() in cmdline]
    client_snapshots = [(pid, cmdline) for pid, cmdline in snapshots if argv0(cmdline) == "curl"]
    exec_leaks = [
        record for record in exec_log.split(b"\n") if PLACEHOLDER.encode() in record
    ]

    print("release_requests=%d" % len(release_requests))
    print("client_snapshots=%d" % len(client_snapshots))
    print("exec_records=%d" % len([record for record in exec_log.split(b"\n") if record]))
    print("other_user_environ_denied=%s" % ("yes" if environ_denied else "no"))
    print("client_uids=%s" % (",".join(sorted(client_uids)) or "none"))
    print("installer_exit=%s" % installer.returncode)

    if leaked or exec_leaks:
        print("FAIL: test_release_lookup_hides_github_token_from_other_users")
        if leaked:
            print(
                "uid %s read the installer credential from a child process argument vector"
                % OTHER_UID
            )
            for pid, cmdline in leaked:
                print("pid %d argv: %s" % (pid, format_argv(cmdline)))
        if exec_leaks:
            print("a child execve argument contained the installer credential")
            for record in exec_leaks:
                print("exec argv: %s" % format_argv(record))
        return 1

    problems = []
    if installer.returncode != 0:
        problems.append("installer exited %s" % installer.returncode)
        problems.append(redact(stderr)[-2000:])
        problems.append(redact(stdout)[-1000:])
    if not release_requests:
        problems.append("release lookup was not requested")
        problems.append("paths: " + ", ".join(ReleaseServer.requests))
    if not client_snapshots:
        problems.append("no curl argument vector was read by uid %s" % OTHER_UID)
    if len(captured_pids) < len(ReleaseServer.requests):
        problems.append(
            "observed %d curl processes for %d HTTP requests"
            % (len(captured_pids), len(ReleaseServer.requests))
        )
    if not environ_denied:
        problems.append("uid %s could read a child environment; the privilege drop did not hold" % OTHER_UID)
    if b"curl" not in exec_log:
        problems.append("shell execve arguments were not recorded")
    if VICTIM_UID not in client_uids:
        problems.append("release lookup did not run as uid %s" % VICTIM_UID)
    if problems:
        print("HARNESS: test_release_lookup_hides_github_token_from_other_users")
        for problem in problems:
            print(problem)
        return 2

    print("PASS: test_release_lookup_hides_github_token_from_other_users")
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except Exception as exc:
        print("HARNESS: %s" % redact(str(exc)), file=sys.stderr)
        sys.exit(2)
PY
