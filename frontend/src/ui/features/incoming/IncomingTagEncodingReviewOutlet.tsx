import { useState } from "react";
import {
  IncomingTagEncodingReviewView,
  type IncomingTagEncodingReviewViewProps,
} from "./IncomingTagEncodingReviewView";

/** The reader gets explicit read intent, not the disclosure's controls. */
export type IncomingTagEncodingReviewModel = Omit<
  IncomingTagEncodingReviewViewProps,
  "locale" | "open" | "onToggle"
>;

type EncodingReader = {
  key: string;
  useModel: (readRequested: boolean) => IncomingTagEncodingReviewModel;
};

export type IncomingTagEncodingReviewSource =
  | IncomingTagEncodingReviewModel
  | EncodingReader;

type EncodingLocale = Pick<IncomingTagEncodingReviewViewProps, "locale">;

function MountedIncomingTagEncodingReviewView({
  useModel,
  locale,
}: Pick<EncodingReader, "useModel"> & EncodingLocale) {
  const [open, setOpen] = useState(false);
  const model = useModel(open);
  return (
    <IncomingTagEncodingReviewView
      {...model}
      locale={locale}
      open={open}
      onToggle={setOpen}
    />
  );
}

export function IncomingTagEncodingReviewOutlet({
  source,
  locale,
}: { source: IncomingTagEncodingReviewSource } & EncodingLocale) {
  if ("useModel" in source)
    return (
      <MountedIncomingTagEncodingReviewView
        key={source.key}
        useModel={source.useModel}
        locale={locale}
      />
    );
  return (
    <MountedIncomingTagEncodingReviewView
      locale={locale}
      useModel={() => source}
    />
  );
}
