/** A model snapshot or a hook owned by a keyed portable leaf. */
export type LibraryModelSource<Model, Args extends unknown[] = []> =
  | Model
  | LibraryModelReader<Model, Args>;

/** Change the key when the entity or the hook implementation changes. */
export type LibraryModelReader<Model, Args extends unknown[] = []> = {
  key: string;
  useModel: (...args: Args) => Model | null;
};
