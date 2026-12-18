import type { Marker } from "@/types/testRun";

export function markerIdentity(marker: Marker): string {
  return JSON.stringify([marker.key, marker.value]);
}

export function markerStatsLink(marker: Marker): string {
  return `/markers/stats?${new URLSearchParams({ key: marker.key, value: marker.value })}`;
}
