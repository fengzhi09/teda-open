import { createRoot } from 'react-dom/client';
import { CustomerDesk } from './CustomerDesk';
import { replay } from './examples';

createRoot(document.getElementById('desk')!).render(<CustomerDesk generate={replay} />);
