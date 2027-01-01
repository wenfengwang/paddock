import { Details } from "@/components/paddock/details";
import { errorTitle, type RaisedError } from "@/components/paddock/format";

export function ErrorNotice({ error }: { error: RaisedError }) {
  return (
    <div
      role="alert"
      className="flex flex-col gap-1 rounded-lg border border-destructive/40 bg-destructive/5 p-3 text-sm"
    >
      <span className="font-medium text-destructive">{errorTitle(error)}</span>
      {error.message && <p className="whitespace-pre-wrap text-muted-foreground">{error.message}</p>}
      <Details facts={{ type: error.type, httpStatus: error.httpStatus }} />
    </div>
  );
}
