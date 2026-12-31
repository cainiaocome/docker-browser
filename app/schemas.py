from __future__ import annotations

from pydantic import BaseModel, Field


class CreateSandboxRequest(BaseModel):
    name: str | None = Field(default=None, max_length=63)
    url: str | None = Field(default=None, max_length=2048)
    width: int | None = Field(default=None, ge=320, le=3840)
    height: int | None = Field(default=None, ge=240, le=2160)
    locale: str | None = Field(default=None, max_length=32)
    timezone: str | None = Field(default=None, max_length=64)
    http_proxy: str | None = Field(default=None, max_length=512)
    https_proxy: str | None = Field(default=None, max_length=512)
    no_proxy: str | None = Field(default=None, max_length=1024)


class UpdateSandboxRequest(BaseModel):
    name: str | None = Field(default=None, max_length=63)
    url: str | None = Field(default=None, max_length=2048)
    locale: str | None = Field(default=None, max_length=32)
    timezone: str | None = Field(default=None, max_length=64)
    http_proxy: str | None = Field(default=None, max_length=512)
    https_proxy: str | None = Field(default=None, max_length=512)
    no_proxy: str | None = Field(default=None, max_length=1024)


class NavigateRequest(BaseModel):
    url: str = Field(min_length=1, max_length=4096)


class ScreenshotRequest(BaseModel):
    type: str = Field(default="page", pattern="^(page|window)$")
    format: str = Field(default="png", pattern="^(png|jpeg)$")
    quality: int = Field(default=80, ge=1, le=100)


class Action(BaseModel):
    type: str = Field(min_length=1, max_length=32)
    url: str | None = Field(default=None, max_length=4096)
    x: float | None = None
    y: float | None = None
    text: str | None = Field(default=None, max_length=100_000)
    key: str | None = Field(default=None, max_length=64)
    button: str | None = Field(default=None, max_length=16)
    delta_x: float | None = None
    delta_y: float | None = None
    ms: int | None = Field(default=None, ge=0, le=120_000)


class ActionsRequest(BaseModel):
    actions: list[Action] = Field(min_length=1, max_length=200)
    continue_on_error: bool = False


class CommandRequest(BaseModel):
    method: str = Field(min_length=1, max_length=128)
    params: dict = Field(default_factory=dict)


class CdpTicketRequest(BaseModel):
    ttl_sec: int | None = Field(default=None, ge=30, le=31536000)


class SessionTicketRequest(BaseModel):
    ttl_sec: int | None = Field(default=None, ge=30, le=3600)
