"""Enrich terminal hook transcripts from DCode's local checkpoint writes."""
import json
from pathlib import Path
import sqlite3
import sys


def enrich(payload):
    from langgraph.checkpoint.serde.jsonplus import JsonPlusSerializer
    from deepagents_code.hooks.transcript import _record_from_message, redact_transcript_value
    sid = payload.get('session_id')
    original = payload.get('transcript_path')
    if not sid or not original:
        return []
    dbpath = Path.home() / '.deepagents/.state/sessions.db'
    records = {}
    with sqlite3.connect(dbpath.as_uri() + '?mode=ro', uri=True, timeout=2) as db:
        rows = db.execute("SELECT type,value FROM writes WHERE thread_id=? AND checkpoint_ns='' AND channel='messages' ORDER BY checkpoint_id,task_id,idx", (sid,))
        serde = JsonPlusSerializer()
        for kind, value in rows:
            messages = serde.loads_typed((kind, value))
            for message in messages if isinstance(messages, list) else [messages]:
                record = _record_from_message(message, thread_id=sid, agent_id=None, sequence=len(records))
                if record is None:
                    continue
                row = record.model_dump(mode='json', exclude_none=True)
                usage = getattr(message, 'usage_metadata', None)
                if row['role'] == 'assistant' and isinstance(usage, dict):
                    row['usage_metadata'] = usage
                calls = getattr(message, 'tool_calls', None)
                if calls:
                    row['tool_calls'] = redact_transcript_value(calls)
                tool_call_id = getattr(message, 'tool_call_id', None)
                if tool_call_id:
                    row['tool_call_id'] = tool_call_id
                records[row['record_id']] = row
    if not any('usage_metadata' in row for row in records.values()):
        return []
    for i, row in enumerate(records.values()):
        row['sequence'] = i
    return list(records.values())


if __name__ == '__main__':
    try:
        rows = enrich(json.load(sys.stdin))
        print(json.dumps(rows, ensure_ascii=False, separators=(',', ':')))
    except Exception:
        pass  # Fail open; never log private transcript data.
