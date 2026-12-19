import http from 'k6/http';
import { check } from 'k6';

export const options = {
  vus: __ENV.VUS ? parseInt(__ENV.VUS) : 5,
  duration: __ENV.DURATION || '25m',
};

export default function () {
  const res = http.get('http://gateway:8080/work');
  check(res, {
    'status 200': (r) => r.status === 200,
    'status 502': (r) => r.status === 502,
    'status 503': (r) => r.status === 503,
    'status 504': (r) => r.status === 504,
    'no response (status 0)': (r) => r.status === 0,
  });
}
