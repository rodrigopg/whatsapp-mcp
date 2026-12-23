import asyncio
import logging
import unicodedata
from datetime import datetime
from dataclasses import dataclass, field
from typing import Optional, List, Tuple, Dict, Any
import os
import httpx
import requests
import math
import tempfile
import urllib.parse
import audio
import media_files
import tts

# This server runs over MCP's stdio transport, where stdout carries JSON-RPC
# framing — a stray print() either corrupts that stream or is silently
# discarded, so it's not a usable diagnostic channel. logging defaults to
# stderr, which stdio-transport MCP servers can safely use for diagnostics.
logger = logging.getLogger(__name__)

# install.sh passes WHATSAPP_BRIDGE_PORT; honour it when no full URL is given, as transcribe.py does.
WHATSAPP_API_BASE_URL = os.environ.get(
    "WHATSAPP_API_BASE_URL", f"http://localhost:{os.environ.get('WHATSAPP_BRIDGE_PORT') or '8080'}/api"
)
WHATSAPP_API_AUTH_TOKEN = os.environ.get("WHATSAPP_API_AUTH_TOKEN", "")

REQUEST_TIMEOUT = 30
# The bridge waits up to 75 s for WhatsApp to acknowledge a message or a new group,
# so a shorter client timeout would report a failure for something that happened.
SEND_TIMEOUT = 120
# Media is uploaded or downloaded inside the same request.
MEDIA_TIMEOUT = 300

# Only literal REST errors from the Go handlers and their validators are public.
# Formatted errors can contain stored messages, names or host paths.
_PUBLIC_BRIDGE_ERRORS = {
    "Forbidden: browser requests are not accepted without API_AUTH_TOKEN",
    "Forbidden: unexpected Host header (see API_ALLOWED_HOSTS)",
    "Group name is required",
    "Group name must be 25 characters or fewer",
    "Invalid JID",
    "Invalid action: must be one of add, remove, promote, demote",
    "Invalid group_jid: must be a @g.us JID",
    "Invalid invite link or code",
    'Invalid media: must be one of "", audio',
    "Invalid participant: empty string",
    "Invalid request format",
    "Invalid request: archive (true|false) required",
    "Invalid request: at least one of name, topic, announce, locked required",
    "Invalid request: chat_jid and message_id required",
    "Invalid request: chat_jid is required",
    "Invalid request: chat_jid required",
    "Invalid request: chat_jid, message_id and options required",
    "Invalid request: chat_jid, question and options required",
    "Invalid request: group_jid and participants required",
    "Invalid request: group_jid required",
    "Invalid request: link required",
    "Invalid request: new_text must not be empty",
    "Invalid request: phones required",
    "Invalid state: must be one of composing, paused",
    "Message ID and Chat JID are required",
    "Message or media path is required",
    "Method not allowed",
    "No stored messages for this chat; cannot request earlier history",
    "No valid participants after parsing",
    "QR not available",
    "Recipient is required",
    "a message from the owner never closes a matter",
    "as_of is required: an ISO-8601 instant with offset, e.g. 2026-10-12T07:00:00-03:00",
    "by must be confirmed|owner",
    "certainty must be clear|uncertain",
    "chat_jid and expect_name_prefix are required",
    "chat_jid is required",
    "chat_jid must be a user or group JID",
    "chat_jids must include a chat",
    "count must be between 1 and 50",
    "deadline must be a date YYYY-MM-DD",
    "decision must be accept|reject|remove",
    "event request limits exceeded",
    "expect_name_prefix is required",
    "invalid after timestamp",
    "invalid group message sender: expected a PN or LID author",
    "invalid request body",
    "jid is required",
    "mentions are only supported for text messages",
    "message_id is required",
    "mode must be full (default) or recovery",
    "name must be one of: regular, regular_low, regular_high, critical_block, critical_unblock_low",
    "owed_by must be owner|other and origin request|demand|promise|event",
    "phone required",
    "poll message not found in local history",
    "poll not found in the local database",
    "poll not found: this bridge has not seen that poll",
    "query is required",
    "query required",
    "recipient, name and phone_number are required",
    "reply_to_message_id is only supported for text messages",
    "sender_jid is required",
    "sender_phone_number is required",
    "the author is no longer in the group and the bridge does not know their address in it, so WhatsApp would drop this action",
    "the owner's own chat is not supported",
    "unknown group message sender: message not found in this chat",
    "unknown group message sender: message store unavailable",
    "unknown group message sender: stored author is empty or identifies the group",
    "up_to must be an ISO-8601 instant with offset",
}

# Cache of sender_jid -> resolved name, avoids one HTTP round trip per message
# when formatting a batch of messages (format_message is called per-message).
_sender_name_cache: Dict[str, str] = {}


class BridgeError(RuntimeError):
    """A bridge failure safe to show to MCP clients."""

    def __init__(self, message: str, status: Optional[int] = None):
        super().__init__(message)
        self.status = status


def _auth_headers() -> Dict[str, str]:
    if WHATSAPP_API_AUTH_TOKEN:
        return {"Authorization": f"Bearer {WHATSAPP_API_AUTH_TOKEN}"}
    return {}


def _api_request(method: str, path: str, timeout: int = REQUEST_TIMEOUT, **kwargs) -> requests.Response:
    url = f"{WHATSAPP_API_BASE_URL}{path}"
    headers = {**kwargs.pop("headers", {}), **_auth_headers()}
    try:
        if method == "POST":
            return requests.post(url, headers=headers, timeout=timeout, **kwargs)
        return requests.request(method, url, headers=headers, timeout=timeout, **kwargs)
    except requests.Timeout as error:
        logger.warning("Bridge %s %s timed out (%s)", method, path, type(error).__name__)
        raise BridgeError("Bridge request timed out; the operation may still complete, check before retrying") from None
    except requests.RequestException as error:
        logger.warning("Bridge %s %s unavailable (%s)", method, path, type(error).__name__)
        raise BridgeError("Bridge unavailable; check that it is running and reachable") from None


def _bridge_result(response: requests.Response | httpx.Response, require_success: bool = False) -> dict:
    status = response.status_code
    invalid_json = False
    try:
        result = response.json()
    except ValueError:
        result = None
        invalid_json = True
    if status != 200:
        logger.warning("Bridge request failed: HTTP %s", status)
        reason = {
            400: "Invalid bridge request; check the tool arguments",
            401: "Bridge authentication failed; check WHATSAPP_API_AUTH_TOKEN",
            403: "Bridge access denied; check API_AUTH_TOKEN and API_ALLOWED_HOSTS",
            404: "Requested chat, message or resource not found",
            429: "Bridge rate limit reached; retry later",
            503: "WhatsApp is not connected; check the bridge connection",
        }.get(status, "Bridge request failed")
        detail = result.get("error") or result.get("message") if isinstance(result, dict) else None
        if invalid_json:
            detail = response.text.rstrip("\n")
        if (400 <= status < 500 and status not in (401, 429)
                and isinstance(detail, str) and detail in _PUBLIC_BRIDGE_ERRORS):
            reason = detail
        if status == 429:
            retry = result.get("retry_after") if isinstance(result, dict) else None
            if retry is None:
                retry = response.headers.get("Retry-After")
                if isinstance(retry, str) and retry.isascii() and retry.isdigit() and len(retry) < 10:
                    retry = int(retry)
            if type(retry) in (int, float) and 0 <= retry < 1e9 and math.isfinite(retry):
                reason = f"Bridge rate limit reached; retry in {retry:g} seconds"
        raise BridgeError(f"{reason} (HTTP {status})", status)
    if invalid_json:
        logger.warning("Bridge returned invalid JSON: HTTP %s", status)
        raise BridgeError("Bridge returned invalid JSON")
    if not isinstance(result, dict):
        logger.warning("Bridge returned an invalid response: HTTP %s type=%s", status, type(result).__name__)
        raise BridgeError("Bridge returned an invalid response")
    if (require_success and result.get("success") is not True) or result.get("success") is False or result.get("error"):
        # Error bodies can echo message content, so log only diagnostic metadata.
        logger.warning("Bridge operation failed: HTTP %s success=%s error_type=%s", status,
                       result.get("success") is True, type(result.get("error")).__name__)
        raise BridgeError("Bridge operation failed; check the tool arguments and bridge status")
    return result


def _api_post(path: str, payload: dict, timeout: int = REQUEST_TIMEOUT) -> dict:
    """POST to the bridge, raising a safe error instead of fabricating an empty result."""
    return _bridge_result(_api_request("POST", path, timeout=timeout, json=payload))


def _strip_accents(text: Optional[str]) -> Optional[str]:
    """Lowercase and remove diacritics so searches match regardless of accents."""
    if text is None:
        return None
    decomposed = unicodedata.normalize('NFD', text)
    return ''.join(c for c in decomposed if unicodedata.category(c) != 'Mn').lower()


def _normalize_phone(phone: str) -> str:
    return phone.replace('+', '').replace(' ', '').replace('-', '')


def _parse_ts(value: Optional[str]) -> Optional[datetime]:
    """Parse an RFC3339/ISO-8601 timestamp coming from the bridge JSON.
    Returns None for falsy input or unparseable strings (never raises)."""
    if not value:
        return None
    try:
        return datetime.fromisoformat(value.replace('Z', '+00:00'))
    except (ValueError, TypeError):
        return None


@dataclass
class Message:
    timestamp: datetime
    sender: str
    content: str
    is_from_me: bool
    chat_jid: str
    id: str
    chat_name: Optional[str] = None
    media_type: Optional[str] = None
    reactions: List[dict] = field(default_factory=list)

@dataclass
class Chat:
    jid: str
    name: Optional[str]
    last_message_time: Optional[datetime]
    last_message: Optional[str] = None
    last_sender: Optional[str] = None
    last_is_from_me: Optional[bool] = None

    @property
    def is_group(self) -> bool:
        """Determine if chat is a group based on JID pattern."""
        return self.jid.endswith("@g.us")

@dataclass
class Contact:
    phone_number: str
    name: Optional[str]
    jid: str

@dataclass
class MessageContext:
    message: Message
    before: List[Message]
    after: List[Message]


def _message_from_dict(d: dict) -> Message:
    return Message(
        timestamp=_parse_ts(d.get("timestamp")),
        sender=d.get("sender"),
        chat_name=d.get("chat_name"),
        content=d.get("content"),
        is_from_me=d.get("is_from_me", False),
        chat_jid=d.get("chat_jid"),
        id=d.get("id"),
        media_type=d.get("media_type"),
        reactions=d.get("reactions") or [],
    )


def _chat_from_dict(d: dict) -> Chat:
    return Chat(
        jid=d.get("jid"),
        name=d.get("name"),
        last_message_time=_parse_ts(d.get("last_message_time")),
        last_message=d.get("last_message"),
        last_sender=d.get("last_sender"),
        last_is_from_me=d.get("last_is_from_me"),
    )


def get_sender_name(sender_jid: str) -> str:
    if not sender_jid:
        return "Unknown sender"
    if sender_jid in _sender_name_cache:
        return _sender_name_cache[sender_jid]

    result = _api_post("/sender_name", {"sender_jid": sender_jid})
    name = result.get("name", sender_jid)
    _sender_name_cache[sender_jid] = name
    return name

def _one_line(text) -> str:
    """A name or label on a single line: whoever chose it cannot start a new line of output with it."""
    return " ".join(str(text).split())


def format_message(message: Message, show_chat_info: bool = True, *, sender_name: Optional[str] = None) -> str:
    """Format a single message, using the bridge's sender name when supplied.

    Text, names and reactions are written by other people. Only the first line of an entry starts with
    "[<time>]": names are kept on one line, every further line of the text starts with "  | ", and "Me"
    is shown only for the owner's own messages (anyone else calling themselves that gets their id added).
    """
    output = ""
    ts_str = f"{message.timestamp:%Y-%m-%d %H:%M:%S}" if message.timestamp else "unknown time"

    if show_chat_info and message.chat_name:
        output += f"[{ts_str}] Chat: {_one_line(message.chat_name)} "
    else:
        output += f"[{ts_str}] "

    content_prefix = ""
    if message.id:
        ids = f"Message ID: {_one_line(message.id)} - Chat JID: {_one_line(message.chat_jid)}"
        content_prefix = f"[{_one_line(message.media_type)} - {ids}] " if message.media_type else f"[{ids}] "

    try:
        if message.is_from_me is True:
            sender_name = "Me"
        else:
            sender_name = _one_line(sender_name if sender_name is not None else get_sender_name(message.sender))
            if sender_name.casefold() == "me":
                sender_name = f'"{sender_name}" ({_one_line(message.sender)})'
        content = "\n  | ".join((message.content or "").splitlines())
        output += f"From: {sender_name}: {content_prefix}{content}\n"
        if message.reactions:
            reactions = ", ".join(f"{_one_line(r['emoji'])} ({_one_line(get_sender_name(r['sender']))})" for r in message.reactions)
            output += f"Reactions: {reactions}\n"
    except BridgeError:
        raise
    except Exception as e:
        logger.warning("Error formatting message %s: %s", message.id, e)
    return output

def format_messages_list(messages: List[Message], show_chat_info: bool = True) -> None:
    output = ""
    if not messages:
        output += "No messages to display."
        return output

    for message in messages:
        output += format_message(message, show_chat_info)
    return output

def list_messages(
    after: Optional[str] = None,
    before: Optional[str] = None,
    sender_phone_number: Optional[str] = None,
    chat_jid: Optional[str] = None,
    query: Optional[str] = None,
    limit: int = 20,
    page: int = 0,
    include_context: bool = True,
    context_before: int = 1,
    context_after: int = 1
) -> str:
    """Get messages matching the specified criteria with optional context."""
    if after:
        try:
            datetime.fromisoformat(after)
        except ValueError:
            raise ValueError(f"Invalid date format for 'after': {after}. Please use ISO-8601 format.")

    if before:
        try:
            datetime.fromisoformat(before)
        except ValueError:
            raise ValueError(f"Invalid date format for 'before': {before}. Please use ISO-8601 format.")

    payload = {
        "after": after,
        "before": before,
        "sender_phone_number": _normalize_phone(sender_phone_number) if sender_phone_number else None,
        "chat_jid": chat_jid,
        "query": query,
        "limit": limit,
        "page": page,
    }
    if include_context:
        payload.update(include_context=True, context_before=context_before, context_after=context_after)

    result = _api_post("/messages", payload)
    data = result.get("messages")
    if not isinstance(data, list) or any(not isinstance(m, dict) for m in data):
        raise BridgeError("Bridge returned an invalid messages response")
    messages = [_message_from_dict(m) for m in data]

    if include_context and result.get("context_included") is not True and messages:
        messages_with_context = []
        context_failures = []
        for msg in messages:
            try:
                context = get_message_context(msg.id, context_before, context_after)
                messages_with_context.extend(context.before)
                messages_with_context.append(context.message)
                messages_with_context.extend(context.after)
            except BridgeError:
                raise
            except Exception as e:
                context_failures.append(f"{msg.id} ({e})")
                messages_with_context.append(msg)

        output = format_messages_list(messages_with_context, show_chat_info=True)
        if context_failures:
            output += (
                f"\n[Warning: context lookup failed for {len(context_failures)} message(s), "
                f"showing them without surrounding context: {'; '.join(context_failures)}]"
            )
        return output

    return format_messages_list(messages, show_chat_info=True)


def wait_for_messages(
    chat_jids: Optional[List[str]] = None,
    after: Optional[str] = None,
    after_message_id: Optional[str] = None,
    debounce_seconds: int = 15,
    timeout_seconds: int = 300,
    include_from_me: bool = False,
    limit: int = 20,
    after_chat_jid: Optional[str] = None,
) -> str:
    """Wait for a batch of WhatsApp messages from a synchronous script."""
    return asyncio.run(wait_for_messages_async(
        chat_jids=chat_jids,
        after=after,
        after_message_id=after_message_id,
        debounce_seconds=debounce_seconds,
        timeout_seconds=timeout_seconds,
        include_from_me=include_from_me,
        limit=limit,
        after_chat_jid=after_chat_jid,
    ))


async def wait_for_messages_async(
    chat_jids: Optional[List[str]] = None,
    after: Optional[str] = None,
    after_message_id: Optional[str] = None,
    debounce_seconds: int = 15,
    timeout_seconds: int = 300,
    include_from_me: bool = False,
    limit: int = 20,
    after_chat_jid: Optional[str] = None,
) -> str:
    """Wait for a batch of WhatsApp messages using one cancellable bridge request."""
    for name, value, minimum, maximum in (
        ("timeout_seconds", timeout_seconds, 1, 600),
        ("debounce_seconds", debounce_seconds, 0, 300),
        ("limit", limit, 1, 50),
    ):
        if not minimum <= value <= maximum:
            raise ValueError(f"{name} must be between {minimum} and {maximum}")
    if chat_jids:
        if len(chat_jids) > 50:
            raise ValueError("chat_jids must contain at most 50 entries")
        if any(not jid.strip() for jid in chat_jids):
            raise ValueError("chat_jids must not contain blank entries")

    payload = {
        "chat_jids": chat_jids,
        "after": after,
        "after_message_id": after_message_id,
        "debounce_seconds": debounce_seconds,
        "timeout_seconds": timeout_seconds,
        "include_from_me": include_from_me,
        "limit": limit,
    }
    if after_chat_jid is not None:
        payload["after_chat_jid"] = after_chat_jid
    try:
        async with httpx.AsyncClient(follow_redirects=True) as client:
            response = await client.post(
                f"{WHATSAPP_API_BASE_URL}/events/wait",
                json=payload,
                headers=_auth_headers(),
                timeout=timeout_seconds + 15,
            )
    except httpx.TimeoutException as error:
        logger.warning("Bridge POST /events/wait timed out (%s)", type(error).__name__)
        raise BridgeError("Bridge request timed out") from None
    except httpx.RequestError as error:
        logger.warning("Bridge POST /events/wait unavailable (%s)", type(error).__name__)
        raise BridgeError("Bridge unavailable; check that it is running and reachable") from None

    if response.status_code == 404:
        return "Update or recompile the WhatsApp bridge to support /api/events/wait (HTTP 404)."
    if response.status_code == 429:
        return "The WhatsApp bridge reached its active watcher limit (HTTP 429). Try again after a watcher finishes."
    result = _bridge_result(response, require_success=True)
    messages = result.get("messages")
    if result.get("timed_out") is True or messages == []:
        watched = result.get("resolved_chat_jids") or chat_jids or []
        chats = ", ".join(_one_line(jid) for jid in watched) or "all chats"
        return f"No new messages received before timeout ({timeout_seconds}s). Watched chats: {chats}"
    if not isinstance(messages, list) or any(not isinstance(message, dict) for message in messages):
        raise BridgeError("Bridge returned an invalid messages response")
    return "".join(
        format_message(
            _message_from_dict(message),
            sender_name=message.get("sender_name") or message.get("sender") or "Unknown sender",
        )
        for message in messages
    )


def get_message_context(
    message_id: str,
    before: int = 5,
    after: int = 5
) -> MessageContext:
    """Get context around a specific message."""
    try:
        result = _api_post("/message_context", {
            "message_id": message_id,
            "before": before,
            "after": after,
        })
    except BridgeError as e:
        # The bridge answers an unknown message ID with HTTP 400; that is "not found", not a bridge failure.
        if e.status in (400, 404):
            raise ValueError(f"Message with ID {message_id} not found") from None
        raise

    msg_data = result.get("message")
    if not msg_data:
        raise ValueError(f"Message with ID {message_id} not found")

    target_message = _message_from_dict(msg_data)
    before_messages = [_message_from_dict(m) for m in result.get("before", [])]
    after_messages = [_message_from_dict(m) for m in result.get("after", [])]

    return MessageContext(
        message=target_message,
        before=before_messages,
        after=after_messages
    )


def list_chats(
    query: Optional[str] = None,
    limit: int = 20,
    page: int = 0,
    include_last_message: bool = True,
    sort_by: str = "last_active"
) -> List[Chat]:
    """Get chats matching the specified criteria."""
    result = _api_post("/chats", {
        "query": query,
        "limit": limit,
        "page": page,
        "include_last_message": include_last_message,
        "sort_by": sort_by,
    })

    return [_chat_from_dict(c) for c in result.get("chats", [])]


def list_active_chats(
    after: Optional[str] = None,
    before: Optional[str] = None,
    include_groups: bool = False,
) -> List[dict]:
    """Conversations with at least one message in the window, as the bridge returns them."""
    result = _api_post("/chats/active", {"after": after, "before": before, "include_groups": include_groups})
    return result.get("chats", [])


def search_contacts(query: str) -> List[Contact]:
    """Search contacts by name or phone number."""
    result = _api_post("/contacts/search", {"query": query})

    return [
        Contact(
            phone_number=c.get("phone_number"),
            name=c.get("name"),
            jid=c.get("jid"),
        )
        for c in result.get("contacts", [])
    ]


def get_contact_chats(jid: str, limit: int = 20, page: int = 0) -> List[Chat]:
    """Get all chats involving the contact.

    Args:
        jid: The contact's JID to search for
        limit: Maximum number of chats to return (default 20)
        page: Page number for pagination (default 0)
    """
    result = _api_post("/contacts/chats", {
        "jid": jid,
        "limit": limit,
        "page": page,
    })

    return [_chat_from_dict(c) for c in result.get("chats", [])]


def get_last_interaction(jid: str) -> str:
    """Get most recent message involving the contact."""
    result = _api_post("/contacts/last_interaction", {"jid": jid})

    # The endpoint has been described two ways (`formatted` string vs raw
    # `message` object); accept either so a mismatch with the bridge implementation
    # doesn't silently break this call.
    if "formatted" in result and result.get("formatted") is not None:
        return result["formatted"]

    msg_data = result.get("message")
    if not msg_data:
        return None

    message = _message_from_dict(msg_data)
    return format_message(message)


def get_chat(chat_jid: str, include_last_message: bool = True) -> Optional[Chat]:
    """Get chat metadata by JID."""
    result = _api_post("/chat", {
        "chat_jid": chat_jid,
        "include_last_message": include_last_message,
    })

    chat_data = result.get("chat")
    if not chat_data:
        return None

    return _chat_from_dict(chat_data)


def get_direct_chat_by_contact(sender_phone_number: str) -> Optional[Chat]:
    """Get chat metadata by sender phone number (handles LID contacts)."""
    result = _api_post("/chat/by_contact", {"sender_phone_number": _normalize_phone(sender_phone_number)})

    chat_data = result.get("chat")
    if not chat_data:
        return None

    return _chat_from_dict(chat_data)

def send_message(recipient: str, message: str, reply_to_message_id: str = "", mentions: Optional[List[str]] = None) -> Tuple[bool, str]:
    try:
        # Validate input
        if not recipient:
            return False, "Recipient must be provided"

        payload = {
            "recipient": recipient,
            "message": message,
        }
        if reply_to_message_id:
            payload["reply_to_message_id"] = reply_to_message_id
        if mentions:
            payload["mentions"] = mentions

        response = _api_request("POST", "/send", timeout=SEND_TIMEOUT, json=payload)

        result = _bridge_result(response, require_success=True)
        return result.get("success", False), result.get("message", "Unknown response")

    except BridgeError as e:
        return False, str(e)
    except Exception as e:
        logger.warning("Bridge operation failed (%s)", type(e).__name__)
        return False, "Unexpected bridge operation error; check server logs"

def _send_media(recipient: str, filename: str, data: bytes, legacy_path: str) -> Tuple[bool, str]:
    """Upload a file's bytes to the bridge (/api/send/file), so it works when the bridge runs on
    another machine. A bridge older than this server answers 404 there and gets media_path, the
    old way, which works only when it runs here."""
    try:
        response = _api_request(
            "POST", "/send/file", timeout=MEDIA_TIMEOUT,
            params={"recipient": recipient, "filename": filename},
            data=data,
            headers={"Content-Type": "application/octet-stream"},
        )
        if response.status_code == 404:
            response = _api_request("POST", "/send", timeout=MEDIA_TIMEOUT,
                                    json={"recipient": recipient, "media_path": legacy_path})
        result = _bridge_result(response, require_success=True)
        return result.get("success", False), result.get("message", "Unknown response")
    except BridgeError as e:
        return False, str(e)
    except Exception as e:
        logger.warning("Bridge operation failed (%s)", type(e).__name__)
        return False, "Unexpected bridge operation error; check server logs"


def _send_own_file(recipient: str, path: str) -> Tuple[bool, str]:
    """Send a file this server wrote itself (converted or synthesized audio): no folder check."""
    try:
        with open(path, "rb") as f:
            data = f.read()
    except OSError:
        return False, "The converted audio could not be read"
    return _send_media(recipient, os.path.basename(path), data, path)


def send_uploaded_file(recipient: str, path: str, filename: str) -> Tuple[bool, str]:
    """Send a file the user uploaded through a web upload link (media_links), then delete it."""
    if not recipient:
        return False, "Recipient must be provided"
    try:
        with open(path, "rb") as f:
            data = f.read()
        return _send_media(recipient, filename, data, path)
    except OSError:
        return False, "The uploaded file could not be read"
    finally:
        try:
            os.remove(path)
        except OSError:
            pass


def send_file(recipient: str, media_path: str) -> Tuple[bool, str]:
    if not recipient:
        return False, "Recipient must be provided"
    if not media_path:
        return False, "Media path must be provided"
    try:
        data = media_files.read_outbound(media_path)
    except media_files.MediaError as e:
        return False, str(e)
    return _send_media(recipient, os.path.basename(media_path), data, os.path.abspath(media_path))


def send_audio_message(recipient: str, media_path: str) -> Tuple[bool, str]:
    if not recipient:
        return False, "Recipient must be provided"
    if not media_path:
        return False, "Media path must be provided"
    # The folder check runs before ffmpeg ever opens the file: ffmpeg reads only the checked copy.
    try:
        data = media_files.read_outbound(media_path)
    except media_files.MediaError as e:
        return False, str(e)
    if media_path.endswith(".ogg"):
        return _send_media(recipient, os.path.basename(media_path), data, os.path.abspath(media_path))

    source = converted = None
    try:
        fd, source = tempfile.mkstemp(suffix=os.path.splitext(media_path)[1])
        with os.fdopen(fd, "wb") as f:
            f.write(data)
        try:
            converted = audio.convert_to_opus_ogg_temp(source)
        except Exception as e:
            return False, f"Error converting file to opus ogg. You likely need to install ffmpeg: {str(e)}"
        return _send_own_file(recipient, converted)
    finally:
        for path in (source, converted):
            if path:
                try:
                    os.remove(path)
                except OSError:
                    pass

def send_voice_message(recipient: str, text: str, notice: str = "") -> Tuple[bool, str]:
    """Synthesize text to speech and send it as a WhatsApp voice message.

    If notice is given, it is sent as a text message right before the audio, only after the
    speech was generated (so the two arrive together); if it fails, the audio is not sent.
    """
    if not recipient:
        return False, "Recipient must be provided"
    if not text or not text.strip():
        return False, "Text must be provided"

    ready, reason = tts.engine_ready()
    if not ready:
        return False, reason

    try:
        ogg_path = tts.synthesize(text)
    except tts.TTSError as e:
        return False, f"Text-to-speech failed: {e}"

    try:
        if notice:
            sent, reason = send_message(recipient, notice)
            if not sent:
                return False, f"Notice not sent, voice message skipped: {reason}"
        return _send_own_file(recipient, ogg_path)
    finally:
        try:
            os.remove(ogg_path)
        except OSError:
            pass

def download_media(message_id: str, chat_jid: str) -> Tuple[Optional[str], str]:
    """Get a message's media from the bridge and save it on this machine (media_files.download_dir),
    wherever the bridge runs. Returns (local path or None, status message); a bridge older than
    this server (404 on /api/download/file) gets the old call, which returns its own path."""
    try:
        response = requests.post(
            f"{WHATSAPP_API_BASE_URL}/download/file",
            json={"message_id": message_id, "chat_jid": chat_jid},
            headers=_auth_headers(), timeout=MEDIA_TIMEOUT, stream=True,
        )
        try:
            if response.status_code == 404:
                return _download_media_on_bridge(message_id, chat_jid)
            if response.status_code != 200:
                return None, _download_failure(response)
            filename = urllib.parse.unquote(response.headers.get("X-Media-Filename", ""), errors="strict")
            path = media_files.save_download(response.iter_content(1 << 16), message_id, filename)
        finally:
            response.close()
    except media_files.MediaError as e:
        return None, str(e)
    except requests.RequestException as e:
        logger.warning("Download request error: %s", e)
        return None, "Bridge unreachable"
    except (OSError, UnicodeDecodeError) as e:
        logger.warning("Could not save downloaded media: %s", e)
        return None, "The media could not be saved on this machine"
    except Exception as e:
        logger.warning("Unexpected download error: %s", e)
        return None, "Download failed"
    logger.info("Media downloaded to %s", path)
    return path, "Media downloaded successfully"


def _download_failure(response) -> str:
    """A short, status-based reason; never the bridge's raw text (it can carry server paths)."""
    try:
        result = response.json()
    except ValueError:
        result = None
    if not isinstance(result, dict):
        result = {}
    if response.status_code == 401:
        # Like the other bridge calls, a 401 logs the status only, never the body.
        logger.warning("Download failed: HTTP 401")
        return "HTTP 401 - check WHATSAPP_API_AUTH_TOKEN matches the bridge's API_AUTH_TOKEN"
    logger.warning("Download failed: HTTP %s - %s", response.status_code, result.get("message") or response.text)
    if response.status_code == 404:
        return "Media not found (HTTP 404)"
    if result.get("reason") == "media_gone":
        return "Media is no longer available on WhatsApp's servers"
    return "Download failed"


def _download_media_on_bridge(message_id: str, chat_jid: str) -> Tuple[Optional[str], str]:
    """Old bridges only: download media from a message and return the bridge's file path.

    Args:
        message_id: The ID of the message containing the media
        chat_jid: The JID of the chat containing the message

    Returns:
        A tuple of (file path or None, status message). On failure the message
        is a short, status-based reason (expired media, bad auth token, not
        found, bridge down) so the caller can tell them apart. It never echoes
        the bridge's raw error text: that can carry server paths, and this
        message is returned to MCP clients, including over the remote HTTP
        transport. The raw detail goes to the log instead.
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/download"
        payload = {
            "message_id": message_id,
            "chat_jid": chat_jid
        }

        response = requests.post(url, json=payload, headers=_auth_headers(), timeout=MEDIA_TIMEOUT)

        try:
            result = response.json()
        except ValueError:
            result = None
        if not isinstance(result, dict):
            result = {}

        if response.status_code == 200 and result.get("success", False):
            path = result.get("path")
            logger.info("Media downloaded successfully: %s", path)
            return path, "Media downloaded successfully"

        return None, _download_failure(response)

    except requests.RequestException as e:
        logger.warning("Download request error: %s", e)
        return None, "Bridge unreachable"
    except Exception as e:
        logger.warning("Unexpected download error: %s", e)
        return None, "Download failed"


def create_group(
    name: str,
    participants: List[str],
    is_community: bool = False,
    community_parent_jid: str = "",
) -> Tuple[bool, str, Optional[dict]]:
    try:
        if not name or not name.strip():
            return False, "Group name is required", None
        if not participants:
            return False, "At least one participant is required", None
        payload = {
            "name": name,
            "participants": participants,
            "is_community": is_community,
            "community_parent_jid": community_parent_jid,
        }
        response = _api_request("POST", "/create_group", timeout=SEND_TIMEOUT, json=payload)
        result = _bridge_result(response, require_success=True)
        success = bool(result.get("success", False))
        message = result.get("message", "Unknown response")
        details = {
            "jid": result.get("jid"),
            "name": result.get("name"),
            "participant_count": result.get("participant_count"),
        } if success else None
        return success, message, details
    except BridgeError as e:
        return False, str(e), None
    except Exception as e:
        logger.warning("Bridge operation failed (%s)", type(e).__name__)
        return False, "Unexpected bridge operation error; check server logs", None


def leave_group(jid: str) -> Tuple[bool, str]:
    try:
        if not jid or not jid.strip():
            return False, "Group JID is required"
        response = _api_request("POST", "/leave_group", json={"jid": jid})
        result = _bridge_result(response, require_success=True)
        return bool(result.get("success", False)), result.get("message", "Unknown response")
    except BridgeError as e:
        return False, str(e)
    except Exception as e:
        logger.warning("Bridge operation failed (%s)", type(e).__name__)
        return False, "Unexpected bridge operation error; check server logs"


def mark_chat_read(chat_jid: str, message_ids: List[str], sender_jid: str = "", timestamp: int = 0) -> Tuple[bool, str]:
    try:
        if not chat_jid or not chat_jid.strip():
            return False, "chat_jid is required"
        payload: Dict[str, Any] = {"chat_jid": chat_jid, "message_ids": message_ids}
        if sender_jid:
            payload["sender_jid"] = sender_jid
        if timestamp:
            payload["timestamp"] = timestamp
        response = _api_request("POST", "/mark_chat_read", json=payload)
        result = _bridge_result(response, require_success=True)
        return bool(result.get("success", False)), result.get("message", "Unknown response")
    except BridgeError as e:
        return False, str(e)
    except Exception as e:
        logger.warning("Bridge operation failed (%s)", type(e).__name__)
        return False, "Unexpected bridge operation error; check server logs"


def mark_chat_unread(chat_jid: str) -> Tuple[bool, str]:
    try:
        if not chat_jid or not chat_jid.strip():
            return False, "chat_jid is required"
        response = _api_request("POST", "/mark_chat_unread", json={"chat_jid": chat_jid})
        result = _bridge_result(response, require_success=True)
        return bool(result.get("success", False)), result.get("message", "Unknown response")
    except BridgeError as e:
        return False, str(e)
    except Exception as e:
        logger.warning("Bridge operation failed (%s)", type(e).__name__)
        return False, "Unexpected bridge operation error; check server logs"


def get_group_info(jid: str) -> Tuple[bool, str, Optional[dict]]:
    try:
        if not jid or not jid.strip():
            return False, "Group JID is required", None
        response = _api_request("GET", "/group_info", params={"jid": jid})
        result = _bridge_result(response, require_success=True)
        success = bool(result.get("success", False))
        info = {
            "name": result.get("name", ""),
            "participants": result.get("participants", []),
            "topic": result.get("topic", ""),
            "announce": bool(result.get("announce", False)),
            "locked": bool(result.get("locked", False)),
        }
        return True, "Group info retrieved", info
    except BridgeError as e:
        return False, str(e), None
    except Exception as e:
        logger.warning("Bridge operation failed (%s)", type(e).__name__)
        return False, "Unexpected bridge operation error; check server logs", None


def request_chat_history(chat_jid: str, count: int = 50) -> Tuple[bool, str]:
    if not chat_jid or not chat_jid.strip():
        return False, "chat_jid is required"
    if type(count) is not int or not 1 <= count <= 50:
        return False, "count must be between 1 and 50"
    try:
        response = _api_request("POST", "/chat/backfill", timeout=SEND_TIMEOUT,
                                json={"chat_jid": chat_jid, "count": count})
        result = _bridge_result(response, require_success=True)
        return bool(result.get("success")), result.get("message", "Unknown response")
    except BridgeError as e:
        return False, str(e)


def archive_chat(chat_jid: str, archive: bool) -> Tuple[bool, str]:
    try:
        if not chat_jid or not chat_jid.strip():
            return False, "chat_jid is required"
        response = _api_request("POST", "/archive_chat", json={"chat_jid": chat_jid, "archive": archive})
        result = _bridge_result(response, require_success=True)
        return bool(result.get("success", False)), result.get("message", "Unknown response")
    except BridgeError as e:
        return False, str(e)
    except Exception as e:
        logger.warning("Bridge operation failed (%s)", type(e).__name__)
        return False, "Unexpected bridge operation error; check server logs"


def resolve_contact(phone: str) -> Tuple[bool, str, List[str]]:
    try:
        if not phone or not phone.strip():
            return False, "phone is required", []
        response = _api_request("GET", "/resolve_contact", params={"phone": phone})
        result = _bridge_result(response, require_success=True)
        success = bool(result.get("success", False))
        jids = result.get("jids", []) or []
        return success, result.get("message", "Contact resolved" if success else "Unknown response"), jids
    except BridgeError as e:
        return False, str(e), []
    except Exception as e:
        logger.warning("Bridge operation failed (%s)", type(e).__name__)
        return False, "Unexpected bridge operation error; check server logs", []


def create_poll(chat_jid: str, question: str, options: List[str], selectable_count: int = 1) -> Tuple[bool, str]:
    """Send a poll (2-12 options) to a chat. The bridge validates the limits."""
    try:
        if not chat_jid or not chat_jid.strip():
            return False, "chat_jid is required"
        payload = {"chat_jid": chat_jid, "question": question, "options": options,
                   "selectable_count": selectable_count}
        response = _api_request("POST", "/poll", json=payload)
        result = _bridge_result(response, require_success=True)
        return True, f"Poll sent (message_id: {result.get('message_id', '')})"
    except BridgeError as e:
        return False, str(e)


def send_contact(recipient: str, name: str, phone_number: str) -> Tuple[bool, str]:
    """Send a native contact card. The bridge validates the phone and builds the vCard."""
    try:
        if not recipient or not recipient.strip():
            return False, "recipient is required"
        response = _api_request("POST", "/send_contact",
                                json={"recipient": recipient, "name": name, "phone_number": phone_number})
        result = _bridge_result(response, require_success=True)
        return True, f"Contact sent (message_id: {result.get('message_id', '')})"
    except BridgeError as e:
        return False, str(e)


def matter_call(path: str, payload: dict) -> dict:
    """Call a matters/review route. Returns the bridge's JSON; a refusal or a failure comes back
    as {"error": ...} so the AI client can read the reason and correct itself."""
    try:
        response = _api_request("POST", path, json=payload)
        return _bridge_result(response)
    except BridgeError as e:
        return {"error": str(e)}


def vote_poll(chat_jid: str, message_id: str, options: List[str]) -> Tuple[bool, str]:
    """Cast (or, with no options, retract) the account's own vote in a poll. The bridge validates the options."""
    try:
        if not chat_jid or not chat_jid.strip():
            return False, "chat_jid is required"
        if not message_id or not message_id.strip():
            return False, "message_id is required"
        response = _api_request("POST", "/poll_vote", json={"chat_jid": chat_jid, "message_id": message_id, "options": options})
        result = _bridge_result(response, require_success=True)
        return True, "Vote sent"
    except BridgeError as e:
        return False, str(e)


def get_poll_votes(chat_jid: str, message_id: str) -> Tuple[bool, str, Optional[dict]]:
    try:
        if not chat_jid or not chat_jid.strip():
            return False, "chat_jid is required", None
        if not message_id or not message_id.strip():
            return False, "message_id is required", None
        response = _api_request("POST", "/poll_votes", json={"chat_jid": chat_jid, "message_id": message_id})
        result = _bridge_result(response, require_success=True)
        return True, "Poll votes retrieved", result
    except BridgeError as e:
        return False, str(e), None


def react_to_message(chat_jid: str, message_id: str, emoji: str, from_me: bool = True) -> Tuple[bool, str]:
    """React to a message with an emoji ("" removes the reaction).

    from_me defaults True (your own message). With from_me=False in a group,
    the message and its author must be available in the bridge's local history.
    """
    try:
        if not chat_jid or not chat_jid.strip():
            return False, "chat_jid is required"
        if not message_id or not message_id.strip():
            return False, "message_id is required"
        payload = {
            "chat_jid": chat_jid,
            "message_id": message_id,
            "emoji": emoji,
            "from_me": from_me,
        }
        response = _api_request("POST", "/react", json=payload)
        result = _bridge_result(response, require_success=True)
        return bool(result.get("success", False)), result.get("message", "Unknown response")
    except BridgeError as e:
        return False, str(e)
    except Exception as e:
        logger.warning("Bridge operation failed (%s)", type(e).__name__)
        return False, "Unexpected bridge operation error; check server logs"


def edit_message(chat_jid: str, message_id: str, new_text: str, from_me: bool = True) -> Tuple[bool, str]:
    """Edit the text of a previously sent message.

    from_me is accepted for API symmetry but ignored — WhatsApp (whatsmeow's
    BuildEdit) only allows editing your own messages; the bridge never reads it.
    """
    try:
        if not chat_jid or not chat_jid.strip():
            return False, "chat_jid is required"
        if not message_id or not message_id.strip():
            return False, "message_id is required"
        payload = {
            "chat_jid": chat_jid,
            "message_id": message_id,
            "new_text": new_text,
            "from_me": from_me,
        }
        response = _api_request("POST", "/edit", json=payload)
        result = _bridge_result(response, require_success=True)
        return bool(result.get("success", False)), result.get("message", "Unknown response")
    except BridgeError as e:
        return False, str(e)
    except Exception as e:
        logger.warning("Bridge operation failed (%s)", type(e).__name__)
        return False, "Unexpected bridge operation error; check server logs"


def delete_message(chat_jid: str, message_id: str, from_me: bool = True) -> Tuple[bool, str]:
    """Delete a message for everyone (revoke).

    from_me defaults True (your own message). With from_me=False in a group,
    the message and its author must be available in the bridge's local history.
    Revoking another group member's message requires admin permission; WhatsApp
    may reject the revoke.
    """
    try:
        if not chat_jid or not chat_jid.strip():
            return False, "chat_jid is required"
        if not message_id or not message_id.strip():
            return False, "message_id is required"
        payload = {
            "chat_jid": chat_jid,
            "message_id": message_id,
            "from_me": from_me,
        }
        response = _api_request("POST", "/revoke", json=payload)
        result = _bridge_result(response, require_success=True)
        return bool(result.get("success", False)), result.get("message", "Unknown response")
    except BridgeError as e:
        return False, str(e)
    except Exception as e:
        logger.warning("Bridge operation failed (%s)", type(e).__name__)
        return False, "Unexpected bridge operation error; check server logs"


def update_group_participants(group_jid: str, participants: List[str], action: str) -> Tuple[bool, str, List[dict]]:
    """Update group participants (add/remove/promote/demote).

    Returns (success, message, participants_list). Each participant in the list
    has jid, is_admin, error (0 = applied, non-0 = WhatsApp error code),
    and optionally add_request (true if invitation pending).
    """
    try:
        if not group_jid or not group_jid.strip():
            return False, "group_jid is required", []
        if not participants:
            return False, "participants list is required", []
        payload = {
            "group_jid": group_jid,
            "participants": participants,
            "action": action,
        }
        response = _api_request("POST", "/group_participants", json=payload)
        result = _bridge_result(response, require_success=True)
        return (
            bool(result.get("success", False)),
            result.get("message", "Unknown response"),
            result.get("participants", []),
        )
    except BridgeError as e:
        return False, str(e), []
    except Exception as e:
        logger.warning("Bridge operation failed (%s)", type(e).__name__)
        return False, "Unexpected bridge operation error; check server logs", []


def _group_action(method: str, path: str, **kw) -> Tuple[bool, str, dict]:
    """Call a group route; returns (success, message, raw result dict)."""
    try:
        response = _api_request(method, path, **kw)
        result = _bridge_result(response, require_success=True)
        return bool(result.get("success", False)), result.get("message", "Unknown response"), result
    except BridgeError as e:
        return False, str(e), {}
    except Exception as e:
        logger.warning("Bridge operation failed (%s)", type(e).__name__)
        return False, "Unexpected bridge operation error; check server logs", {}


def get_group_invite_link(group_jid: str, reset: bool = False) -> Tuple[bool, str, Optional[str]]:
    """Get a group's invite link; reset=True revokes the old one and returns a new one."""
    if not group_jid or not group_jid.strip():
        return False, "group_jid is required", None
    if reset:
        ok, msg, res = _group_action("POST", "/group_invite_reset", json={"group_jid": group_jid})
    else:
        ok, msg, res = _group_action("GET", "/group_invite", params={"group_jid": group_jid})
    return ok, msg, res.get("link") if ok else None


def join_group_with_link(link: str) -> Tuple[bool, str, Optional[str]]:
    """Join a group via invite link or bare code. Returns (success, message, group_jid)."""
    if not link or not link.strip():
        return False, "link is required", None
    ok, msg, res = _group_action("POST", "/group_join", json={"link": link})
    return ok, msg, res.get("jid") if ok else None


def update_group_settings(
    group_jid: str,
    name: Optional[str] = None,
    topic: Optional[str] = None,
    announce: Optional[bool] = None,
    locked: Optional[bool] = None,
) -> Tuple[bool, str]:
    """Update group name/topic/announce/locked; only the fields given are changed."""
    if not group_jid or not group_jid.strip():
        return False, "group_jid is required"
    payload: dict = {"group_jid": group_jid}
    for key, val in (("name", name), ("topic", topic), ("announce", announce), ("locked", locked)):
        if val is not None:
            payload[key] = val
    if len(payload) == 1:
        return False, "at least one of name, topic, announce, locked is required"
    ok, msg, _ = _group_action("POST", "/group_settings", json=payload)
    return ok, msg


def send_chat_presence(chat_jid: str, state: str, media: str = "") -> Tuple[bool, str]:
    """Send chat presence (typing/paused).

    state: 'composing' (typing) or 'paused' (stopped).
    media: '' (text, default) or 'audio' (recording).
    """
    try:
        if not chat_jid or not chat_jid.strip():
            return False, "chat_jid is required"
        payload = {
            "chat_jid": chat_jid,
            "state": state,
            "media": media,
        }
        response = _api_request("POST", "/chat_presence", json=payload)
        result = _bridge_result(response, require_success=True)
        return bool(result.get("success", False)), result.get("message", "Unknown response")
    except BridgeError as e:
        return False, str(e)
    except Exception as e:
        logger.warning("Bridge operation failed (%s)", type(e).__name__)
        return False, "Unexpected bridge operation error; check server logs"


def check_whatsapp(phones: List[str]) -> Tuple[bool, str, List[dict]]:
    """Check if phone numbers are on WhatsApp.

    phones: list of phone numbers (with or without +). Each number is checked
    and result includes query (normalized), jid, is_in, and optionally verified_name.
    """
    try:
        if not phones:
            return False, "phones list is required", []
        payload = {"phones": phones}
        response = _api_request("POST", "/is_on_whatsapp", json=payload)
        result = _bridge_result(response, require_success=True)
        return (
            bool(result.get("success", False)),
            result.get("message", "Unknown response"),
            result.get("results", []),
        )
    except BridgeError as e:
        return False, str(e), []
    except Exception as e:
        logger.warning("Bridge operation failed (%s)", type(e).__name__)
        return False, "Unexpected bridge operation error; check server logs", []
