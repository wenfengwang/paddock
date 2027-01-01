"use client";

import { useMarker } from "@paddockai/react";
import { Details } from "@/components/paddock/details";
import { markerText } from "@/components/paddock/format";

export function MarkerRow({ markerId }: { markerId: string }) {
  const marker = useMarker(markerId);
  const text = marker && markerText(marker);
  if (!text) return null;
  const { title, prominent } = text;
  if (!prominent)
    return <Details label={title} facts={{ type: marker.type, data: marker.data }} className="text-center" />;
  return (
    <div className="flex flex-col items-center gap-0.5 text-center text-xs text-muted-foreground">
      <span>{title}</span>
      <Details facts={{ data: marker.data }} />
    </div>
  );
}
