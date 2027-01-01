// SPDX-License-Identifier: Apache-2.0

import {
  filePath,
  longTimeoutMs,
  readContent,
  segment,
  type AuthorOption,
  type CreateVersionResponse,
  type RequestOptions,
  type WriteOptions,
} from "@paddockai/wire";
import { TemplatesRoutes } from "@paddockai/wire/server";

export interface CreateVersionRequest {
  /** The gzip tar the CLI builds from a template directory. */
  bundle: Blob | ArrayBuffer | Uint8Array<ArrayBuffer>;
  /** Says what changed, in at most 16 KiB. The agents made from an earlier version read it. */
  message?: string;
}

/** The templates of a project and their versions. */
export class Templates extends TemplatesRoutes {
  /** Uploads a bundle as the template's next version; one attempt may take up to 10 minutes by default. */
  async createVersion(
    name: string,
    req: CreateVersionRequest,
    o?: WriteOptions & AuthorOption,
  ): Promise<CreateVersionResponse> {
    const form = new FormData();
    form.set("bundle", new Blob([req.bundle]), "bundle.tar.gz");
    if (req.message) form.set("message", req.message);
    const encoded = new Response(form);
    return await this.transport.request({
      method: "POST",
      path: this.at(segment("name", name), "versions"),
      body: await encoded.arrayBuffer(),
      contentType: encoded.headers.get("Content-Type") ?? undefined,
      timeoutMs: longTimeoutMs,
      options: o,
    });
  }

  /** The bytes of a file of a version, by its path in the version, such as paddock.yaml. */
  async readFile(name: string, version: number, path: string, o?: RequestOptions): Promise<Uint8Array> {
    const file = this.at(
      segment("name", name),
      "versions",
      segment("version", String(version)),
      "definition",
      filePath(path),
    );
    return (await readContent(this.transport, file, undefined, o)).data;
  }
}
