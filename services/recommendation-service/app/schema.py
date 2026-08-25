"""Base model for everything this service returns.

The platform's HTTP surface is camelCase — the Go, Java and NestJS services all
emit it, the clients all expect it, and the OpenAPI contract documents it. A
Python service returning snake_case would make the casing of a response depend
on which language happened to implement the endpoint behind it, which is an
implementation detail no client should be able to observe.

Field names stay snake_case in Python, where that is idiomatic; only the wire
format changes. `populate_by_name` keeps both spellings accepted on input, so
parsing a payload written either way still works.
"""

from __future__ import annotations

from pydantic import BaseModel, ConfigDict
from pydantic.alias_generators import to_camel


class ApiModel(BaseModel):
    model_config = ConfigDict(
        alias_generator=to_camel,
        populate_by_name=True,
    )
