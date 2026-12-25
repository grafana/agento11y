"""Provider responses must not retain bytes that follow a gzip or deflate member.

DeepEval's OpenAI model builds ``openai.OpenAI`` / ``AsyncOpenAI`` with no custom
HTTP client, so those clients decode provider bodies with httpx2. A provider
can append bytes after the compressed stream. Reading the body, including
streaming and discarding each decoded chunk, must not keep those bytes.
"""

from __future__ import annotations

import asyncio
import gzip
import threading
import tracemalloc
import zlib
from collections.abc import Iterator
from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import openai
import pytest

_CHUNK = 8 * 1024
_TRAILER_SMALL = 64 * 1024
_TRAILER_LARGE = 2 * 1024 * 1024
# Extra trailer bytes must not show up as a comparable allocation.
_GROWTH_LIMIT = (_TRAILER_LARGE - _TRAILER_SMALL) // 4

_JSON = (
    b'{"id":"x","object":"chat.completion","choices":[{"index":0,'
    b'"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],'
    b'"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}'
)
_SSE = (
    b'data: {"id":"x","object":"chat.completion.chunk","choices":[{"index":0,'
    b'"delta":{"content":"hi"},"finish_reason":null}]}\n\n'
)


@contextmanager
def _provider(body: bytes, encoding: str, content_type: str) -> Iterator[str]:
    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, fmt: str, *args: object) -> None:
            return

        def do_POST(self) -> None:
            length = int(self.headers.get("Content-Length") or 0)
            if length:
                self.rfile.read(length)
            self.send_response(200)
            self.send_header("Content-Type", content_type)
            self.send_header("Content-Encoding", encoding)
            self.send_header("Transfer-Encoding", "chunked")
            self.end_headers()
            view = memoryview(body)
            offset = 0
            while offset < len(view):
                part = view[offset : offset + _CHUNK]
                self.wfile.write(f"{len(part):x}\r\n".encode())
                self.wfile.write(part)
                self.wfile.write(b"\r\n")
                offset += len(part)
            self.wfile.write(b"0\r\n\r\n")
            self.wfile.flush()

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        host, port = server.server_address[:2]
        yield f"http://{host}:{port}/v1"
    finally:
        server.shutdown()
        thread.join(timeout=5)
        server.server_close()


def _encoded(payload: bytes, encoding: str, trailer: int) -> bytes:
    compressed = gzip.compress(payload) if encoding == "gzip" else zlib.compress(payload)
    return compressed + (b"Q" * trailer)


def _consume_sync(mode: str, encoding: str, trailer: int) -> int:
    payload = _SSE if mode == "stream" else _JSON
    content_type = "text/event-stream" if mode == "stream" else "application/json"
    body = _encoded(payload, encoding, trailer)
    with _provider(body, encoding, content_type) as base_url:
        client = openai.OpenAI(api_key="placeholder", base_url=base_url, max_retries=0)
        tracemalloc.start()
        try:
            if mode == "stream":
                stream = client.chat.completions.create(
                    model="m",
                    messages=[{"role": "user", "content": "hi"}],
                    stream=True,
                    timeout=30,
                )
                try:
                    for event in stream:
                        # Touch the decoded chunk, then drop it.
                        if event.choices and event.choices[0].delta is not None:
                            _ = event.choices[0].delta.content
                except openai.APIError:
                    pass
            else:
                try:
                    client.chat.completions.create(
                        model="m",
                        messages=[{"role": "user", "content": "hi"}],
                        timeout=30,
                    )
                except openai.APIError:
                    pass
            _current, peak = tracemalloc.get_traced_memory()
            return peak
        finally:
            tracemalloc.stop()
            client.close()


def _growth(mode: str, encoding: str) -> int:
    small = _consume_sync(mode, encoding, _TRAILER_SMALL)
    large = _consume_sync(mode, encoding, _TRAILER_LARGE)
    return large - small


@pytest.mark.parametrize("encoding", ["gzip", "deflate"])
def test_legitimate_compressed_completion_still_decodes(encoding: str) -> None:
    body = _encoded(_JSON, encoding, trailer=0)
    with _provider(body, encoding, "application/json") as base_url:
        client = openai.OpenAI(api_key="placeholder", base_url=base_url, max_retries=0)
        try:
            completion = client.chat.completions.create(
                model="m",
                messages=[{"role": "user", "content": "hi"}],
                timeout=30,
            )
        finally:
            client.close()
    assert completion.choices[0].message.content == "hi"


@pytest.mark.parametrize("encoding", ["gzip", "deflate"])
def test_streaming_discard_does_not_retain_trailing_compressed_bytes(encoding: str) -> None:
    growth = _growth("stream", encoding)
    assert growth < _GROWTH_LIMIT


@pytest.mark.parametrize("encoding", ["gzip", "deflate"])
def test_buffered_read_does_not_retain_trailing_compressed_bytes(encoding: str) -> None:
    growth = _growth("buffered", encoding)
    assert growth < _GROWTH_LIMIT


def test_async_streaming_discard_does_not_retain_gzip_trailer() -> None:
    async def peak(trailer: int) -> int:
        body = _encoded(_SSE, "gzip", trailer)
        with _provider(body, "gzip", "text/event-stream") as base_url:
            client = openai.AsyncOpenAI(api_key="placeholder", base_url=base_url, max_retries=0)
            tracemalloc.start()
            try:
                stream = await client.chat.completions.create(
                    model="m",
                    messages=[{"role": "user", "content": "hi"}],
                    stream=True,
                    timeout=30,
                )
                try:
                    async for event in stream:
                        if event.choices and event.choices[0].delta is not None:
                            _ = event.choices[0].delta.content
                except openai.APIError:
                    pass
                _current, traced_peak = tracemalloc.get_traced_memory()
                return traced_peak
            finally:
                tracemalloc.stop()
                await client.close()

    small = asyncio.run(peak(_TRAILER_SMALL))
    large = asyncio.run(peak(_TRAILER_LARGE))
    assert large - small < _GROWTH_LIMIT
